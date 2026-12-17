import { ApiError } from "./api";
import type { Assignment } from "./types";

type ObjectValue = Record<string, unknown>;
type Signal = { id: string; generation: number; type: string; payload: ObjectValue; expiresAt: string };
type Reply = { result: "accepted" | "ignored" | "unsupported" | "failed"; status?: ObjectValue };
type Ack = Reply & { id: string };
type Handler = (signal: Signal) => Reply;
type Report = { seq: number; state: ObjectValue; causedBy?: string };
export type SignalExchange = { generation: number; ack?: Ack } & Partial<Report>;
export type SignalPage = { generation: number; signal: Signal | null };

/** A trusted renderer binds once per assignment. Execution is synchronous;
 * deferred actions must also check expiry and the assignment's AbortSignal. */
export type BindSignals = (
  assignment: Assignment, report: (state: ObjectValue, causedBy?: string) => void, lifetime: AbortSignal,
) => Handler | undefined;

/** One exchange at a time. State changes interrupt the wait but not an
 * outstanding ack, which must survive a lost response or credential renewal. */
export class SignalFeed {
  private readonly lifetime = new AbortController();
  private readonly handler?: Handler;
  private poll?: AbortController;
  private report?: Report;
  private encoded?: string;

  constructor(
    private readonly assignment: Assignment,
    private readonly exchange: (body: SignalExchange, signal: AbortSignal) => Promise<SignalPage>,
    private readonly now: () => number,
    private readonly sleep: (ms: number, signal: AbortSignal) => Promise<void>,
    bind?: BindSignals,
  ) {
    this.handler = bind?.(assignment, (state, cause) => this.publish(state, cause), this.lifetime.signal);
  }

  stop(): void {
    this.lifetime.abort();
    this.poll?.abort();
  }

  observe(state: string, itemId?: string): void {
    if (!this.handler) this.publish({ kind: this.assignment.presentationKind, state, itemId });
  }

  private publish(state: ObjectValue, causedBy?: string): void {
    if (this.lifetime.signal.aborted) return;
    const encoded = encodeObject(state, 8192);
    if (!encoded || (this.encoded === encoded && this.report?.causedBy === causedBy)) return;
    this.encoded = encoded;
    const seq = Math.max(this.now(), (this.report?.seq ?? 0) + 1);
    this.report = { seq, state: JSON.parse(encoded), causedBy };
    this.poll?.abort();
  }

  private dispatch(signal: Signal, expires: number): Ack {
    const id = signal.id;
    if (this.lifetime.signal.aborted || !(this.now() < expires)) return { id, result: "ignored" };
    if (!this.handler) return { id, result: "unsupported" };
    try {
      const { result, status } = this.handler(signal);
      const encoded = status && encodeObject(status, 4096);
      return { id, result, status: encoded ? JSON.parse(encoded) : undefined };
    } catch {
      return { id, result: "failed" };
    }
  }

  async run(): Promise<void> {
    const generation = this.assignment.desiredGeneration;
    const lifetime = this.lifetime.signal;
    const seen = new Map<string, { ack: Ack; expires: number }>();
    let ack: Ack | undefined;
    let backoff = 1000;
    while (!lifetime.aborted) {
      const poll = new AbortController();
      this.poll = poll;
      // A disconnected TV may never get a TCP close. Bound even a lost poll.
      const timeout = setTimeout(() => poll.abort(), 15000);
      try {
        const page = await this.exchange({ generation, ...this.report, ack }, poll.signal);
        if (poll.signal.aborted) continue;
        backoff = 1000;
        ack = undefined;
        const now = this.now();
        for (const [id, receipt] of seen) if (receipt.expires <= now) seen.delete(id);
        const signal = page.signal;
        if (page.generation !== generation || !signal?.id || signal.generation !== generation) continue;
        const expires = Date.parse(signal.expiresAt);
        ack = seen.get(signal.id)?.ack ?? this.dispatch(signal, expires);
        if (now < expires) seen.set(ack.id, { ack, expires });
      } catch (error) {
        if (poll.signal.aborted) continue;
        // Assignment polling owns credential rejection. A pre-signals control
        // must not cause the node to unpair or interrupt playback.
        if (error instanceof ApiError && (error.status === 404 || error.status === 405)) backoff = 15000;
        await this.sleep(backoff, lifetime).catch(() => undefined);
        backoff = Math.min(backoff * 2, 15000);
      } finally {
        clearTimeout(timeout);
        this.poll = undefined;
      }
    }
  }
}

function encodeObject(value: ObjectValue, limit: number): string | undefined {
  try {
    const json = JSON.stringify(value);
    if (json?.startsWith("{") && new TextEncoder().encode(json).length <= limit) return json;
  } catch {
    // Do not let a non-JSON renderer value stall subsequent acknowledgements.
  }
  return undefined;
}
