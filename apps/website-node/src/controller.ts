import { ApiError, BrowserNodeApi } from "./api";
import { androidBridge, supportsWebPlacements } from "./android";
import { PlacementBoard } from "./placements";
import type { Overlay } from "./placements";
import { MediaLease } from "./media-lease";
import { SignalFeed, type BindSignals } from "./signals";
import { contentView, toPresentation, withAppToken } from "./presentation";
import type { Presentation } from "./presentation";
import type { CredentialStorage, EventJournal } from "./storage";
import type { Assignment, BrowserCredential, ClaimStarted, ContentState, DisplayMetrics, NodeReport, ReleaseEnvelope, RemoteEvent, RemoteSession, SoftwareTarget } from "./types";

export type NodeView =
  | { phase: "starting" }
  | { phase: "pairing"; claim: ClaimStarted }
  | { phase: "idle"; nodeId: string }
  | { phase: "presenting"; nodeId: string; assignment: Assignment; presentation: Presentation };

export type NodeSnapshot = {
  view: NodeView;
  /** True while the control plane is unreachable; the last presentation keeps playing. */
  offline: boolean;
  remote: RemoteSession | null;
  /** Unexpired placements over a composition's zones; changes never touch `view`. */
  overlays: Overlay[];
};

/** What the renderer observed; reported to the control plane as currentContent. */
export type RenderState = { state: ContentState; itemId?: string; assetId?: string; positionMs?: number; width?: number; height?: number; error?: string };

/** The Android shell's bridge (apps/node-android); update calls are absent in older shells. */
export type AndroidBridge = { appVersion?: () => string; installUpdate?: (json: string) => boolean };

export type ControllerOptions = {
  bindSignals?: BindSignals;
  userAgent?: string;
  sleep?: (ms: number, signal: AbortSignal) => Promise<void>;
  now?: () => number;
  /** Monotonic milliseconds for placement expiry; defaults to performance.now. */
  monotonicNow?: () => number;
  assignmentWaitSeconds?: number;
  /** The version this website-node build was made from. */
  buildVersion?: string;
  /** Defaults to window.CuelightAndroid. */
  android?: AndroidBridge;
  /** Reloads the page to pick up the website-node build control now serves. */
  reload?: () => void;
  /** Settling time between seeing a new control version and reloading. */
  reloadDelayMs?: number;
};

const RENDERER_VERSION = "website-node/0.2.0";
const RELOADED_FOR_KEY = "cuelight-reloaded-for-version";

/** Pairing, assignment, report, and remote-input loops for one browser node. */
export class BrowserNodeController {
  private snapshotValue: NodeSnapshot = { view: { phase: "starting" }, offline: false, remote: null, overlays: [] };
  private readonly listeners = new Set<(snapshot: NodeSnapshot) => void>();
  private readonly remoteListeners = new Set<(event: RemoteEvent) => void>();
  private abort = new AbortController();
  private remoteAbort: AbortController | null = null;
  private signals?: SignalFeed;
  private placements: { abort: AbortController; board: PlacementBoard; assignmentId: string; releaseDigest: string } | null = null;
  private overlayTimer: ReturnType<typeof setTimeout> | undefined;
  private credential: BrowserCredential | null = null;
  private reportSequence: number;
  private display?: DisplayMetrics;
  private latestReport?: Omit<NodeReport, "display" | "sequence" | "eventEpoch" | "reportedAt">;
  private readonly sleep: (ms: number, signal: AbortSignal) => Promise<void>;
  private readonly now: () => number;
  private readonly monotonicNow: () => number;
  private readonly waitSeconds: number;
  private readonly buildVersion: string;
  private readonly android: AndroidBridge | undefined;
  private reloadTimer: ReturnType<typeof setTimeout> | undefined;
  private installRequested = "";
  private journal?: EventJournal;
  private sending?: AbortSignal;
  private rejectionTimer?: ReturnType<typeof setTimeout>;

  constructor(private readonly api: BrowserNodeApi, private readonly storage: CredentialStorage, private readonly options: ControllerOptions = {}) {
    this.sleep = options.sleep || abortableSleep;
    this.now = options.now || Date.now;
    this.monotonicNow = options.monotonicNow || (typeof performance !== "undefined" && typeof performance.now === "function" ? () => performance.now() : Date.now);
    this.waitSeconds = options.assignmentWaitSeconds === undefined ? 25 : options.assignmentWaitSeconds;
    // Millisecond clock seeds a sequence that stays monotonic across reloads.
    this.reportSequence = this.now();
    this.buildVersion = options.buildVersion || __CUELIGHT_VERSION__;
    this.android = options.android || androidBridge;
    api.onServerVersion = (version) => this.serverVersion(version);
  }

  get snapshot(): NodeSnapshot { return this.snapshotValue; }

  subscribe(listener: (snapshot: NodeSnapshot) => void): () => void {
    this.listeners.add(listener);
    return () => { this.listeners.delete(listener); };
  }

  onRemoteEvent(listener: (event: RemoteEvent) => void): () => void {
    this.remoteListeners.add(listener);
    return () => { this.remoteListeners.delete(listener); };
  }

  start(): void {
    this.stop();
    this.abort = new AbortController();
    if (this.android?.installUpdate && typeof window !== "undefined") window.addEventListener("cuelight-android-update", this.androidUpdate);
    void this.main(this.abort.signal);
  }

  stop(): void {
    this.abort.abort();
    if (this.android?.installUpdate && typeof window !== "undefined") window.removeEventListener("cuelight-android-update", this.androidUpdate);
    clearTimeout(this.rejectionTimer);
    this.stopSignals();
    this.stopRemote();
    this.stopPlacements();
    clearTimeout(this.reloadTimer);
    this.reloadTimer = undefined;
  }

  /** The software this node reports: the Android shell's version when it can update itself. */
  private software(): { softwareVersion: string; updateMethod: "browser" | "android" } {
    const android = this.android;
    if (android && android.appVersion && android.installUpdate) return { softwareVersion: android.appVersion(), updateMethod: "android" };
    return { softwareVersion: this.buildVersion, updateMethod: "browser" };
  }

  /**
   * Control serves the website-node build matching its own version, so a
   * different X-Cuelight-Version means a newer page is available. Reload once
   * per control version (a page that still differs after reloading stays put)
   * and never while a pairing code is on screen.
   */
  private serverVersion(version: string): void {
    if (version === this.buildVersion || this.reloadTimer !== undefined || readSession(RELOADED_FOR_KEY) === version) return;
    const delay = this.options.reloadDelayMs === undefined ? 10000 : this.options.reloadDelayMs;
    const attempt = () => {
      if (this.snapshotValue.view.phase === "pairing") {
        this.reloadTimer = setTimeout(attempt, delay);
        return;
      }
      this.reloadTimer = undefined;
      writeSession(RELOADED_FOR_KEY, version);
      (this.options.reload || (() => window.location.reload()))();
    };
    this.reloadTimer = setTimeout(attempt, delay);
  }

  /** Hands a newer signed APK to the Android shell, once per version per page load. */
  private installSoftware(target: SoftwareTarget | undefined): void {
    const android = this.android;
    if (!target || !target.apkUrl || !target.apkSha256 || !android || !android.installUpdate) return;
    const reported = this.software().softwareVersion;
    if (this.installRequested === target.version || compareVersions(target.version, reported) <= 0) return;
    this.installRequested = target.version;
    clearTimeout(this.rejectionTimer);
    try {
      const apkUrl = typeof location === "undefined" ? target.apkUrl : new URL(target.apkUrl, location.href).toString();
      if (!android.installUpdate(JSON.stringify({ version: target.version, apkUrl, apkSha256: target.apkSha256 }))) {
        // A refusal normally posts an asynchronous `ignored` event with the reason.
        this.rejectionTimer = setTimeout(() => this.installFailure("Android rejected the update"), 1000);
      }
    } catch (error) {
      this.installFailure(error instanceof Error ? error.message : "Android installer unavailable");
    }
  }

  private readonly androidUpdate = (event: Event): void => {
    const detail = (event as CustomEvent).detail;
    if (!this.installRequested || !detail || (detail.version != null && detail.version !== this.installRequested)) return;
    if (detail.status !== "failed" && detail.status !== "ignored") return;
    clearTimeout(this.rejectionTimer);
    if (detail.status === "ignored" && detail.reason === "in-progress") return;
    const message = detail.message || detail.reason;
    this.installFailure(typeof message === "string" && message ? message : "Android installation failed");
  };

  private installFailure(message: string): void {
    const journal = this.journal;
    if (!journal || !this.installRequested) return;
    // WebView on a LAN origin may have getRandomValues but not randomUUID.
    const bytes = crypto.getRandomValues(new Uint8Array(16));
    bytes[6] = (bytes[6]! & 15) | 64;
    bytes[8] = (bytes[8]! & 63) | 128;
    const id = Array.from(bytes, (byte, i) => ([4, 6, 8, 10].includes(i) ? "-" : "") + byte.toString(16).padStart(2, "0")).join("");
    const error = message.replace(/https?:\/\/\S+/gi, "[URL]").slice(0, 1024);
    journal.pending.push({
      epoch: journal.epoch, sequence: ++journal.sequence, id, occurredAt: new Date(this.now()).toISOString(),
      type: "software.update.failed", data: { version: this.installRequested, error },
    });
    this.storage.saveEvents(journal);
    void this.flushFailures();
  }

  /** Control requires a gap-free sequence per credential epoch. Replay the exact
   * event until acknowledged, including after a lost reply or WebView reload. */
  private async flushFailures(): Promise<void> {
    const journal = this.journal;
    const signal = this.abort.signal;
    if (!journal?.pending.length || this.sending === signal) return;
    this.sending = signal;
    try {
      while (journal.pending.length && this.credential?.eventEpoch === journal.epoch && !signal.aborted) {
        const event = journal.pending[0]!;
        const ack = await this.api.appendFailure(this.credential.token, event, signal);
        if (signal.aborted || this.journal !== journal || ack.epoch !== journal.epoch || ack.acknowledgedThrough < event.sequence) return;
        journal.pending.shift();
        this.storage.saveEvents(journal);
      }
    } catch (error) {
      if (!signal.aborted && !(error instanceof ApiError)) throw error;
      // Retry with the current credential on the next assignment poll.
    } finally {
      if (this.sending === signal) this.sending = undefined;
    }
  }

  /** Forget the credential locally and show a fresh pairing code. */
  unpair(): void {
    this.storage.clear();
    this.credential = null;
    this.latestReport = undefined;
    this.journal = undefined;
    this.installRequested = "";
    this.start();
  }

  reportDisplay(display: DisplayMetrics): void {
    this.display = display;
    if (this.snapshotValue.view.phase === "idle" || this.latestReport?.desiredGenerationSeen ===
        (this.snapshotValue.view.phase === "presenting" ? this.snapshotValue.view.assignment.desiredGeneration : undefined)) {
      void this.sendReport();
    }
  }

  /** Called by the renderer whenever playback state changes. */
  async reportRender(render: RenderState, generation?: number): Promise<void> {
    const view = this.snapshotValue.view;
    if (view.phase !== "presenting" || (generation !== undefined && generation !== view.assignment.desiredGeneration)) return;
    this.signals?.observe(render.state, render.itemId);
    const { assignment, presentation } = view;
    const rendering = presentation.kind !== "unsupported" && !render.error;
    const presentationKind = presentation.kind === "unsupported" ? presentation.presentationKind : presentation.kind;
    const digest = rendering ? presentation.releaseDigest : null;
    const previous = this.latestReport?.currentContent;
    const sameItem = previous?.releaseDigest === presentation.releaseDigest && previous.itemId === render.itemId;
    this.latestReport = {
      desiredGenerationSeen: assignment.desiredGeneration,
      observedGeneration: rendering ? assignment.desiredGeneration : 0,
      presentationKind,
      renderingReleaseDigest: digest,
      candidateReleaseDigest: presentation.releaseDigest,
      healthyReleaseDigest: digest,
      lastKnownGoodReleaseDigest: digest,
      currentContent: {
        releaseDigest: presentation.releaseDigest, presentationKind, state: render.state,
        transitionedAt: sameItem && previous.state === render.state ? previous.transitionedAt : new Date(this.now()).toISOString(),
        itemId: render.itemId, assetId: render.assetId, positionMs: render.positionMs,
        width: render.width ?? (sameItem ? previous.width : undefined),
        height: render.height ?? (sameItem ? previous.height : undefined),
      },
      conditions: [rendering
        ? { type: "Rendering", status: true, reason: "BrowserPlayback" }
        : { type: "Rendering", status: false, reason: presentation.kind === "unsupported" ? "UnsupportedPresentation" : "PlaybackFailed", message: presentation.kind === "unsupported" ? presentation.reason : render.error }],
    };
    await this.sendReport();
  }

  // Static renderers produce no further transitions. Renew evidence on the
  // long poll, never from assignment intent or a previous renderer.
  private async heartbeat(): Promise<void> {
    const view = this.snapshotValue.view;
    if (view.phase === "presenting" && this.latestReport?.desiredGenerationSeen === view.assignment.desiredGeneration &&
        this.latestReport.candidateReleaseDigest === view.assignment.releaseDigest) {
      await this.sendReport();
    }
  }

  private async sendReport(): Promise<void> {
    const credential = this.credential;
    if (!credential) return;
    const report = this.snapshotValue.view.phase === "idle" ? {
      desiredGenerationSeen: 0, observedGeneration: 0, presentationKind: null,
      renderingReleaseDigest: null, candidateReleaseDigest: null, healthyReleaseDigest: null, lastKnownGoodReleaseDigest: null,
      conditions: [],
    } : this.latestReport;
    if (!report) return;
    this.reportSequence = Math.max(this.reportSequence + 1, this.now());
    try {
      await this.api.report(credential.token, {
        ...report, eventEpoch: credential.eventEpoch, sequence: this.reportSequence,
        display: this.display, reportedAt: new Date(this.now()).toISOString(),
      });
    } catch (error) {
      if (isUnauthorized(error) && this.credential === credential) this.unpair();
    }
  }

  private async main(signal: AbortSignal): Promise<void> {
    while (!signal.aborted) {
      this.credential = this.storage.load();
      if (!this.credential) {
        const credential = await this.pair(signal);
        if (!credential) return;
        this.storage.save(credential);
        this.credential = credential;
      }
      await this.serve(signal);
    }
  }

  private async pair(signal: AbortSignal): Promise<BrowserCredential | null> {
    let failures = 0;
    while (!signal.aborted) {
      try {
        const claim = await this.api.startClaim(this.options.userAgent || "");
        failures = 0;
        this.update({ view: { phase: "pairing", claim }, offline: false, remote: null });
        const credential = await this.awaitClaim(claim, signal);
        if (credential) return credential;
      } catch {
        if (signal.aborted) return null;
        failures += 1;
        this.update({ offline: true });
        await this.sleep(backoff(failures), signal).catch(() => undefined);
      }
    }
    return null;
  }

  /** Polls one claim until it is redeemed (credential) or expires (null). */
  private async awaitClaim(claim: ClaimStarted, signal: AbortSignal): Promise<BrowserCredential | null> {
    const interval = Math.max(1, claim.pollIntervalSeconds) * 1000;
    while (!signal.aborted && this.now() < Date.parse(claim.expiresAt)) {
      await this.sleep(interval, signal).catch(() => undefined);
      if (signal.aborted) return null;
      try {
        const status = await this.api.pollClaim(claim.claimId, claim.pollToken);
        this.update({ offline: false });
        if (status.status === "claimed") return status.credential;
      } catch (error) {
        if (error instanceof ApiError && (error.status === 410 || error.status === 401)) return null;
        this.update({ offline: true });
      }
    }
    return null;
  }

  /** Runs the assignment loop until the credential is rejected or the controller stops. */
  private async serve(signal: AbortSignal): Promise<void> {
    const credential = this.credential;
    if (!credential) return;
    if (this.android?.installUpdate && this.journal?.epoch !== credential.eventEpoch) {
      const stored = this.storage.loadEvents();
      this.journal = stored?.epoch === credential.eventEpoch ? stored : { epoch: credential.eventEpoch, sequence: 0, pending: [] };
      this.installRequested = "";
    }
    if (this.snapshotValue.view.phase === "starting" || this.snapshotValue.view.phase === "pairing") {
      this.update({ view: { phase: "idle", nodeId: credential.nodeId } });
    }
    let etag = "";
    const media = new MediaLease(this.api, this.now, this.monotonicNow);
    let mediaRelease: ReleaseEnvelope | null = null;
    let failures = 0;
    let capabilitiesSent = false;
    while (!signal.aborted && this.credential) {
      try {
        await this.renewIfDue();
        const token = this.credential.token;
        if (this.journal?.pending.length) void this.flushFailures();
        if (!capabilitiesSent) {
          await this.api.putCapabilities(token, { ...capabilities(), ...this.software() });
          capabilitiesSent = true;
        }
        if (mediaRelease && await media.ensure(token)) {
          // Refresh the mounted sources directly, without a release refetch,
          // remote restart or change to placement expiry deadlines.
          if (signal.aborted) return;
          const view = this.snapshotValue.view;
          if (view.phase === "presenting") {
            this.update({ view: { ...view, presentation: toPresentation(mediaRelease, media.url) } });
          }
          this.placements?.board.refreshMediaUrls(media.url);
          this.refreshOverlays();
        }
        const poll = await this.api.pollAssignment(token, etag, this.waitSeconds, signal);
        if (signal.aborted) return;
        failures = 0;
        if (this.snapshotValue.offline) this.update({ offline: false });
        if ("unassigned" in poll) {
          etag = "";
          mediaRelease = null;
          this.stopSignals();
          this.stopRemote();
          this.stopPlacements();
          if (this.snapshotValue.view.phase !== "idle") this.update({ view: { phase: "idle", nodeId: credential.nodeId }, remote: null });
          await this.sleep(this.waitSeconds * 1000, signal).catch(() => undefined);
          continue;
        }
        if ("notModified" in poll) {
          await this.heartbeat();
          continue;
        }
        this.installSoftware(poll.assignment.software);
        if (!poll.assignment.releaseId) {
          // Software-only: nothing to present, but keep long-polling on its ETag.
          mediaRelease = null;
          etag = poll.etag;
          this.stopSignals();
          this.stopRemote();
          this.stopPlacements();
          if (this.snapshotValue.view.phase !== "idle") this.update({ view: { phase: "idle", nodeId: credential.nodeId }, remote: null });
          continue;
        }
        const current = this.snapshotValue.view;
        if (current.phase === "presenting" && current.assignment.id === poll.assignment.id &&
            current.assignment.desiredGeneration === poll.assignment.desiredGeneration &&
            current.assignment.releaseDigest === poll.assignment.releaseDigest) {
          etag = poll.etag;
          if (!this.signals) this.startSignals(poll.assignment, current.presentation);
          this.update({ view: { ...current, assignment: poll.assignment } });
          await this.heartbeat();
          continue;
        }
        this.stopSignals();
        const release = await this.api.release(token, poll.assignment.releaseId);
        if (signal.aborted) return;
        const needsMedia = release.payload.presentation.kind !== "web";
        if (needsMedia) await media.ensure(token);
        let presentation = toPresentation(release, media.url);
        if (presentation.kind === "web" && presentation.appAccess && presentation.mediaId) {
          try {
            const app = await this.api.appToken(token, presentation.mediaId);
            presentation = { ...presentation, url: withAppToken(presentation.url, app.token, app.apiUrl) };
          } catch (error) {
            // Network failures and a rejected credential go through the poll loop's handling; a refused grant fails the presentation.
            if (!(error instanceof ApiError) || isUnauthorized(error)) throw error;
            presentation = { kind: "unsupported", releaseDigest: presentation.releaseDigest, presentationKind: "web", reason: `App token unavailable: ${error.message}` };
          }
        }
        if (signal.aborted) return;
        etag = poll.etag;
        mediaRelease = needsMedia ? release : null;
        this.startSignals(poll.assignment, presentation);
        this.syncPlacements(poll.assignment, presentation, media.url);
        this.update({ view: { phase: "presenting", nodeId: credential.nodeId, assignment: poll.assignment, presentation }, remote: null });
        this.syncRemote(poll.assignment, presentation.kind === "web" && presentation.appAccess);
        if (presentation.kind === "unsupported") void this.reportRender({ state: "off_air", error: presentation.reason });
      } catch (error) {
        if (signal.aborted) return;
        if (isUnauthorized(error)) {
          this.storage.clear();
          this.credential = null;
          this.latestReport = undefined;
          this.journal = undefined;
          this.installRequested = "";
          clearTimeout(this.rejectionTimer);
          this.stopSignals();
          this.stopRemote();
          this.stopPlacements();
          this.update({ view: { phase: "starting" }, remote: null, offline: false });
          return;
        }
        failures += 1;
        this.update({ offline: true });
        await this.sleep(backoff(failures), signal).catch(() => undefined);
      }
    }
  }

  private async renewIfDue(): Promise<void> {
    const credential = this.credential;
    if (!credential || this.now() < Date.parse(credential.renewAfter)) return;
    const renewed = await this.api.renew(credential.token);
    this.storage.save(renewed);
    this.credential = renewed;
  }

  private startSignals(assignment: Assignment, presentation: Presentation): void {
    if (presentation.kind === "unsupported" || (presentation.kind === "web" && presentation.appAccess)) return;
    if (presentation.releaseDigest !== assignment.releaseDigest || assignment.nodeId !== this.credential?.nodeId) return;
    this.signals = new SignalFeed(assignment, (body, signal) => this.api.exchangeSignals(this.credential!.token, body, signal),
      this.now, abortableSleep, this.options.bindSignals);
    void this.signals.run();
  }

  private stopSignals(): void {
    this.signals?.stop();
    this.signals = undefined;
  }

  /** Opens the remote session; an app access page reads its events itself, so the node only keeps it alive. */
  private syncRemote(assignment: Assignment, appAccess: boolean): void {
    this.stopRemote();
    if (!assignment.remoteInput || !this.credential) {
      if (this.snapshotValue.remote) this.update({ remote: null });
      return;
    }
    const abort = new AbortController();
    this.remoteAbort = abort;
    void this.remoteLoop(assignment.desiredGeneration, appAccess, abort.signal);
  }

  private stopRemote(): void {
    if (this.remoteAbort) this.remoteAbort.abort();
    this.remoteAbort = null;
  }

  /**
   * Runs the placement feed while a composition is presented. The same
   * assignment and release keep their feed and overlays across assignment updates.
   */
  private syncPlacements(assignment: Assignment, presentation: Presentation, artifactUrl: MediaLease["url"]): void {
    if (presentation.kind !== "composition" || !this.credential) {
      this.stopPlacements();
      return;
    }
    const current = this.placements;
    if (current && current.assignmentId === assignment.id && current.releaseDigest === presentation.releaseDigest) return;
    this.stopPlacements();
    const state = { abort: new AbortController(), board: new PlacementBoard(assignment.id, presentation.composition.layers), assignmentId: assignment.id, releaseDigest: presentation.releaseDigest };
    this.placements = state;
    void this.placementLoop(state.board, state.abort.signal, artifactUrl);
  }

  /** Ends the feed and its expiry timer and removes every overlay. */
  private stopPlacements(): void {
    if (this.placements) this.placements.abort.abort();
    this.placements = null;
    clearTimeout(this.overlayTimer);
    this.overlayTimer = undefined;
    if (this.snapshotValue.overlays.length > 0) this.update({ overlays: [] });
  }

  /**
   * Long-polls full placement snapshots. Overlays keep expiring on their local
   * deadlines while the feed is failing. The assignment loop owns credential
   * rejection, since a concurrent renewal can invalidate an in-flight poll.
   */
  private async placementLoop(board: PlacementBoard, signal: AbortSignal, artifactUrl: MediaLease["url"]): Promise<void> {
    let after = "";
    let failures = 0;
    while (!signal.aborted && this.credential) {
      try {
        const token = this.credential.token;
        const snapshot = await this.api.placements(token, after, this.waitSeconds, signal);
        if (signal.aborted) return;
        failures = 0;
        board.apply(snapshot, this.monotonicNow(), (content) => contentView(content, artifactUrl));
        if (typeof snapshot.revision === "string") after = snapshot.revision;
        this.refreshOverlays();
      } catch (error) {
        if (signal.aborted) return;
        failures += 1;
        await this.sleep(backoff(failures), signal).catch(() => undefined);
      }
    }
  }

  /** Publishes the unexpired overlays and arms a timer for the next local deadline. */
  private refreshOverlays(): void {
    clearTimeout(this.overlayTimer);
    this.overlayTimer = undefined;
    const state = this.placements;
    if (!state) return;
    const now = this.monotonicNow();
    const overlays = state.board.active(now);
    const shown = this.snapshotValue.overlays;
    if (overlays.length !== shown.length || overlays.some((overlay, index) => overlay.id !== shown[index]!.id || overlay.content !== shown[index]!.content)) this.update({ overlays });
    const next = state.board.nextDeadline();
    // Capped so a long wait still converges if the timer is delayed or throttled.
    if (next !== null) this.overlayTimer = setTimeout(() => this.refreshOverlays(), Math.min(Math.max(next - now, 0), 60000));
  }

  private async remoteLoop(generation: number, appAccess: boolean, signal: AbortSignal): Promise<void> {
    let after = 0;
    let failures = 0;
    let session: RemoteSession | null = null;
    let renewAt = 0;
    while (!signal.aborted && this.credential) {
      try {
        if (!session || this.now() >= renewAt) {
          session = await this.api.createRemoteSession(this.credential.token, generation);
          if (signal.aborted) return;
          const ttl = Date.parse(session.expiresAt) - this.now();
          renewAt = this.now() + Math.max(1000, ttl - Math.min(180000, ttl / 2));
          failures = 0;
          this.update({ remote: session });
        }
        if (appAccess) {
          // The app owns input. Probe only session liveness so a control restart
          // cannot leave a dead QR on screen until the next scheduled renewal.
          const delay = renewAt - this.now();
          await this.sleep(session.showQr ? Math.min(60000, delay) : delay, signal);
          if (signal.aborted) return;
          if (this.now() < renewAt && session.showQr) {
            await this.api.remoteEvents(this.credential.token, session.sessionId, Number.MAX_SAFE_INTEGER, 0, signal);
            failures = 0;
          }
          continue;
        }
        const page = await this.api.remoteEvents(this.credential.token, session.sessionId, after, 25, signal);
        failures = 0;
        after = page.nextSequence;
        for (const event of page.events) for (const listener of this.remoteListeners) listener(event);
      } catch (error) {
        if (signal.aborted) return;
        if (error instanceof ApiError && (error.status === 404 || error.status === 410)) session = null;
        failures += 1;
        await this.sleep(backoff(failures), signal).catch(() => undefined);
      }
    }
  }

  private update(patch: Partial<NodeSnapshot>): void {
    this.snapshotValue = { ...this.snapshotValue, ...patch };
    for (const listener of this.listeners) listener(this.snapshotValue);
  }
}

function isUnauthorized(error: unknown): boolean {
  return error instanceof ApiError && error.status === 401;
}

function backoff(failures: number): number {
  return Math.min(30000, 1000 * Math.pow(2, Math.min(failures, 5)));
}

/** Semantic-version precedence of MAJOR.MINOR.PATCH[-PRERELEASE]; unparseable versions sort lowest. */
function compareVersions(a: string, b: string): number {
  const pattern = /^(\d+)\.(\d+)\.(\d+)(?:-([0-9A-Za-z.-]+))?$/;
  const left = pattern.exec(a);
  const right = pattern.exec(b);
  if (!left || !right) return left ? 1 : right ? -1 : 0;
  for (let index = 1; index <= 3; index += 1) {
    const difference = Number(left[index]) - Number(right[index]);
    if (difference !== 0) return difference;
  }
  const leftPre = left[4] || "";
  const rightPre = right[4] || "";
  if (leftPre === rightPre) return 0;
  if (!leftPre || !rightPre) return leftPre ? -1 : 1;
  const leftParts = leftPre.split(".");
  const rightParts = rightPre.split(".");
  for (let index = 0; index < Math.min(leftParts.length, rightParts.length); index += 1) {
    const x = leftParts[index] || "";
    const y = rightParts[index] || "";
    if (x === y) continue;
    const xNumeric = /^\d+$/.test(x);
    const yNumeric = /^\d+$/.test(y);
    if (xNumeric && yNumeric) return Number(x) - Number(y);
    if (xNumeric !== yNumeric) return xNumeric ? -1 : 1;
    return x < y ? -1 : 1;
  }
  return leftParts.length - rightParts.length;
}

/** sessionStorage survives the reload it guards; private modes and old TV browsers may lack it. */
function readSession(key: string): string | null {
  try { return typeof sessionStorage === "undefined" ? null : sessionStorage.getItem(key); } catch { return null; }
}

function writeSession(key: string, value: string): void {
  try { if (typeof sessionStorage !== "undefined") sessionStorage.setItem(key, value); } catch { /* reload loops are then only bounded by the delay */ }
}

function abortableSleep(ms: number, signal: AbortSignal): Promise<void> {
  return new Promise((resolve, reject) => {
    if (signal.aborted) { reject(new Error("aborted")); return; }
    const timer = setTimeout(() => { signal.removeEventListener("abort", onAbort); resolve(); }, ms);
    const onAbort = () => { clearTimeout(timer); reject(new Error("aborted")); };
    signal.addEventListener("abort", onAbort, { once: true });
  });
}

function capabilities() {
  const video = typeof document === "undefined" ? null : document.createElement("video");
  const accepted = ["video/mp4", "video/webm", "image/png", "image/jpeg", "image/gif", "image/webp"].filter((type) =>
    type.indexOf("image/") === 0 || (video !== null && video.canPlayType(type) !== ""));
  return {
    platform: "browser",
    architecture: typeof navigator === "undefined" ? "unknown" : (navigator.platform || "unknown"),
    protocolVersion: "1.0",
    rendererVersion: RENDERER_VERSION,
    profileId: "browser",
    features: ["media", "media-schedule", "web", "composition", "gallery-v1", "signals-v1", ...(supportsWebPlacements() ? ["web-placements"] : [])],
    acceptedMediaTypes: accepted,
    outputReady: true,
    clockReliable: true,
  };
}
