import { describe, expect, it, vi } from "vitest";
import { ApiError } from "./api";
import { SignalFeed, type SignalExchange, type SignalPage } from "./signals";

const assignment = { id: "a", nodeId: "n", desiredGeneration: 3, releaseId: "r", releaseDigest: "d", presentationKind: "media" as const };
const now = Date.UTC(2026, 11, 17);
const signal = { generation: 3, id: "3cbe4932-da8e-470d-90a1-00b82b228eca", type: "slides.next", payload: {}, expiresAt: new Date(now + 45000).toISOString() };

describe("hosted signals", () => {
  it("deduplicates retries and publishes local changes without waiting out a poll", async () => {
    const requests: SignalExchange[] = [];
    let publish!: (state: Record<string, unknown>) => void;
    let page = 1;
    const feed = new SignalFeed(assignment, async (request, abort) => {
      requests.push(request);
      if (requests.length <= 2) return { generation: 3, signal };
      return new Promise<SignalPage>((_, reject) => abort.addEventListener("abort", () => reject(new Error("aborted"))));
    }, () => now, async () => undefined, (_, report) => {
      publish = report;
      return (command) => {
        report({ page: ++page }, command.id);
        return { result: "accepted", status: { page } };
      };
    });
    const finished = feed.run();
    try {
      await vi.waitFor(() => expect(requests).toHaveLength(3));
      expect(requests[1]).toMatchObject({ state: { page: 2 }, causedBy: signal.id, ack: { id: signal.id, result: "accepted", status: { page: 2 } } });
      expect(requests[2]).toEqual(requests[1]);
      publish({ page: 2 }); // Local action removes the cause even on the same page.
      await vi.waitFor(() => expect(requests).toHaveLength(4));
      expect(requests[3]).toMatchObject({ seq: now + 1, state: { page: 2 }, causedBy: undefined, ack: requests[1]!.ack });
    } finally {
      feed.stop();
      await finished;
    }
  });

  it("rejects stale polls, expired messages, and late delivery after teardown", async () => {
    const handle = vi.fn(() => ({ result: "accepted" as const }));
    const requests: SignalExchange[] = [];
    const feed = new SignalFeed(assignment, async (request) => {
      requests.push(request);
      if (requests.length === 1) return { generation: 2, signal };
      if (requests.length === 2) return { generation: 3, signal: { ...signal, generation: 2 } };
      if (requests.length === 3) return { generation: 3, signal: { ...signal, expiresAt: new Date(now).toISOString() } };
      feed.stop();
      return { generation: 3, signal };
    }, () => now, async () => undefined, () => handle);
    await feed.run();
    expect(handle).not.toHaveBeenCalled();
    expect(requests.map(x => x.ack?.result)).toEqual([undefined, undefined, undefined, "ignored"]);
  });

  it("backs off on old control and sends unsupported without dispatching input", async () => {
    const requests: SignalExchange[] = [];
    const sleep = vi.fn(async () => undefined);
    const feed = new SignalFeed(assignment, async (request) => {
      requests.push(request);
      if (requests.length === 1) throw new ApiError(404, "not found");
      if (requests.length === 3) feed.stop();
      return { generation: 3, signal };
    }, () => now, sleep);
    feed.observe("paused");
    await feed.run();
    expect(sleep).toHaveBeenCalledWith(15000, expect.any(AbortSignal));
    expect(requests[2]).toMatchObject({ generation: 3, ack: { id: signal.id, result: "unsupported" }, state: { kind: "media", state: "paused" } });
  });
});
