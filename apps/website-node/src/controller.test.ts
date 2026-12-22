import { describe, expect, it, vi } from "vitest";
import { BrowserNodeApi } from "./api";
import { BrowserNodeController } from "./controller";
import type { ControllerOptions, NodeSnapshot } from "./controller";
import { isWebItem, nextScheduleChange, scheduledItem, toPresentation } from "./presentation";
import type { MediaItem } from "./presentation";
import { MemoryCredentialStorage } from "./storage";
import type { BrowserCredential, CompositionLayer, ReleaseEnvelope } from "./types";

type Route = (init: RequestInit, url: string) => Response | Promise<Response>;

const DIGEST = "a".repeat(64);
const release: ReleaseEnvelope = {
  id: "release-1",
  digest: "d".repeat(64),
  payload: {
    presentation: { kind: "media", media: { playback: { fit: "fit", loop: true, muted: true, volume: 0, orientation: 0 } } },
    artifacts: [{ digest: DIGEST, size: 10, mediaType: "video/mp4" }],
  },
};
const assignment = { id: "as-1", nodeId: "node-1", releaseId: "release-1", releaseDigest: release.digest, desiredGeneration: 3 };

function json(status: number, body?: unknown, headers: Record<string, string> = {}): Response {
  return new Response(body === undefined ? null : JSON.stringify(body), { status, headers: { "content-type": "application/json", ...headers } });
}

function hang(init: RequestInit): Promise<Response> {
  return new Promise((_, reject) => init.signal && init.signal.addEventListener("abort", () => reject(new Error("aborted"))));
}

function harness(routes: Record<string, Route>, now = () => Date.parse("2026-10-03T12:00:00Z"), sleep: (ms: number, signal: AbortSignal) => Promise<void> = async () => undefined, options: ControllerOptions = {}) {
  const calls: { key: string; auth: string; url: string; body?: unknown }[] = [];
  const fetcher = async (url: string, init: RequestInit = {}) => {
    const path = url.replace("/api/v1/browser-node", "").split("?")[0] || "";
    const key = `${init.method} ${path}`;
    const headers = (init.headers || {}) as Record<string, string>;
    calls.push({ key, auth: headers.authorization || "", url, body: init.body });
    const route = routes[key] ?? (key === "POST /media-tokens" ? () => json(200, { token: "cm1.page", expiresInSeconds: 7200 }) : undefined);
    if (!route) return json(500, { detail: `unexpected ${key}` });
    return route(init, url);
  };
  const storage = new MemoryCredentialStorage();
  const controller = new BrowserNodeController(new BrowserNodeApi("", fetcher), storage, { now, sleep, assignmentWaitSeconds: 1, buildVersion: "0.2.0", ...options });
  return { controller, storage, calls };
}

/** Resolves once the controller publishes a snapshot satisfying predicate. */
function waitFor(controller: BrowserNodeController, predicate: (snapshot: NodeSnapshot) => boolean): Promise<void> {
  return new Promise((resolve) => {
    if (predicate(controller.snapshot)) { resolve(); return; }
    const unsubscribe = controller.subscribe((snapshot) => { if (predicate(snapshot)) { unsubscribe(); resolve(); } });
  });
}

const credential: BrowserCredential = { nodeId: "node-1", token: "tok-1", expiresAt: "2026-11-01T00:00:00Z", renewAfter: "2026-10-15T00:00:00Z", eventEpoch: "epoch" };
const claim = { claimId: "claim-1", code: "K7QM4XPD", displayCode: "K7QM-4XPD", pollToken: "poll-1", expiresAt: "2026-10-03T12:10:00Z", pollIntervalSeconds: 1, pairUrl: "https://console/pair?code=K7QM4XPD" };

const compositionLayers: CompositionLayer[] = [
  { id: "lower", name: "Lower third", x: 0, y: 860, width: 1920, height: 220, zIndex: 10, allowPlacements: true, allowedKinds: ["text", "media"], maxTtlSeconds: 600 },
  { id: "base", name: "Skylight", x: 0, y: 0, width: 1920, height: 1080, zIndex: 0, content: { kind: "web", url: "https://skylight.example/stream" }, allowPlacements: false, allowedKinds: [], maxTtlSeconds: 0 },
  { id: "logo", name: "Logo", x: 1700, y: 40, width: 180, height: 180, zIndex: 5, content: { kind: "media", mediaId: "m-1", artifactDigest: DIGEST, mediaType: "image/png" }, allowPlacements: false, allowedKinds: [], maxTtlSeconds: 0 },
];
function withLayers(layers: CompositionLayer[]): ReleaseEnvelope {
  return { ...release, payload: { presentation: { kind: "composition", composition: { id: "comp-1", width: 1920, height: 1080, layers } }, artifacts: [] } };
}
const compositionRelease = withLayers(compositionLayers);

describe("BrowserNodeController", () => {
  it("renews a static renderer on the long poll, never before rendering or after replacement", async () => {
    let now = Date.parse("2026-10-03T12:00:00Z");
    let polls = 0;
    let respond!: (response: Response) => void;
    const { controller, storage, calls } = harness({
      "PUT /player/capabilities": () => json(204),
      "GET /player/assignment": () => {
        if (++polls === 1) return json(200, assignment, { etag: '"assignment-3"' });
        return new Promise<Response>(resolve => { respond = resolve; });
      },
      "GET /player/releases/release-1": () => json(200, release),
      "POST /player/reports": () => json(204),
    }, () => now);
    const reports = () => calls.filter(c => c.key === "POST /player/reports").map(c => JSON.parse(String(c.body)));
    const next = async (response: Response) => {
      const poll = polls;
      now += 25_000;
      respond(response);
      await vi.waitFor(() => expect(polls).toBe(poll + 1));
    };
    storage.save(credential);
    controller.start();
    try {
      await vi.waitFor(() => expect(polls).toBe(2));
      await next(json(304));
      expect(reports()).toHaveLength(0);
      await controller.reportRender({ state: "playing" }, 3);
      await next(json(304));
      const [first, heartbeat] = reports();
      expect(heartbeat.currentContent).toEqual(first.currentContent);
      expect(heartbeat.sequence).toBeGreaterThan(first.sequence);
      expect(Date.parse(heartbeat.reportedAt) - Date.parse(first.reportedAt)).toBe(25_000);
      await controller.reportRender({ state: "ended", positionMs: 6000 }, 3);
      await next(json(304));
      expect(reports().slice(2).map(r => r.currentContent.state)).toEqual(["ended", "ended"]);
      await next(json(200, { ...assignment, id: "other", desiredGeneration: 4 }));
      await next(json(304));
      expect(reports()).toHaveLength(4);
    } finally {
      controller.stop();
    }
  });

  it("retries a lost renderer failure on reconnect for the same candidate only", async () => {
    let polls = 0;
    let releasePoll!: (response: Response) => void;
    const received: Array<Record<string, unknown>> = [];
    let offline = true;
    const { controller, storage } = harness({
      "PUT /player/capabilities": () => json(204),
      "GET /player/assignment": () => {
        if (++polls === 1) return json(200, assignment, { etag: '"3"' });
        return new Promise<Response>(resolve => { releasePoll = resolve; });
      },
      "GET /player/releases/release-1": () => json(200, release),
      "POST /player/reports": init => {
        if (offline) throw new TypeError("connection lost");
        received.push(JSON.parse(String(init.body)));
        return json(204);
      },
    });
    storage.save(credential);
    controller.start();
    try {
      await vi.waitFor(() => expect(polls).toBe(2));
      await controller.reportRender({ state: "off_air", error: "decode failed" }, 3);
      offline = false;
      releasePoll(json(304));
      await vi.waitFor(() => expect(polls).toBe(3));
      expect(received).toMatchObject([{ desiredGenerationSeen: 3, candidateReleaseDigest: release.digest, renderingReleaseDigest: null, conditions: [{ reason: "PlaybackFailed" }] }]);
      releasePoll(json(200, { ...assignment, id: "other", desiredGeneration: 4 }));
      await vi.waitFor(() => expect(polls).toBe(4));
      releasePoll(json(304));
      await vi.waitFor(() => expect(polls).toBe(5));
      expect(received).toHaveLength(1);
    } finally {
      controller.stop();
    }
  });

  it("pairs, stores the credential, and presents the assigned media with a tokenized artifact URL", async () => {
    let polls = 0;
    let assignmentCalls = 0;
    const { controller, storage, calls } = harness({
      "POST /claims": () => json(201, claim),
      "GET /claims/claim-1": () => (++polls < 2 ? json(200, { status: "pending" }) : json(200, { status: "claimed", credential })),
      "PUT /player/capabilities": () => json(204),
      "GET /player/assignment": (init) => (++assignmentCalls === 1 ? json(200, assignment, { etag: "\"assignment-3\"" }) : hang(init)),
      "GET /player/releases/release-1": () => json(200, release),
    });
    const phases: string[] = [];
    controller.subscribe((snapshot) => { phases.push(snapshot.view.phase); });
    const presenting = waitFor(controller, (snapshot) => snapshot.view.phase === "presenting");
    controller.start();
    await presenting;
    controller.stop();

    expect(phases).toContain("pairing");
    expect(storage.load()).toEqual(credential);
    expect(calls.find((call) => call.key === "GET /claims/claim-1")!.auth).toBe("Bearer poll-1");
    expect(calls.find((call) => call.key === "GET /player/assignment")!.auth).toBe("Bearer tok-1");
    const view = controller.snapshot.view;
    if (view.phase !== "presenting" || view.presentation.kind !== "media") throw new Error("not presenting media");
    expect(calls.find((call) => call.key === "POST /media-tokens")!.auth).toBe("Bearer tok-1");
    expect(view.presentation.item.url).toBe(`/api/v1/browser-node/player/artifacts/${DIGEST}/content?access_token=cm1.page`);
    expect(view.presentation.item.element).toBe("video");
  });

  it("retires the renderer before loading an app even when a delayed poll ignores abort", async () => {
    let polls = 0;
    const handle = vi.fn(() => ({ result: "accepted" as const }));
    let oldPoll!: AbortSignal;
    let reply!: (response: Response) => void;
    const { controller, storage, calls } = harness({
      "PUT /player/capabilities": () => json(204),
      "GET /player/assignment": init => {
        if (++polls === 1) return json(200, assignment);
        if (polls === 2) return json(200, { ...assignment, id: "next", releaseId: "app", desiredGeneration: 4 });
        return hang(init);
      },
      "GET /player/releases/release-1": () => json(200, release),
      "GET /player/releases/app": () => {
        reply(json(200, { generation: 3, signal: { id: "test", type: "next", payload: {}, generation: 3, expiresAt: credential.expiresAt } }));
        return json(200, { ...webRelease({ url: "https://app.example/", appAccess: true, mediaId: "app" }), id: "app" });
      },
      "POST /player/app-tokens": () => json(201, { token: "launch", apiUrl: "https://control.example/api/v1" }),
      "POST /player/signals:exchange": init => {
        oldPoll = init.signal!;
        return new Promise<Response>(resolve => { reply = resolve; });
      },
    }, undefined, undefined, { bindSignals: () => handle });
    storage.save(credential);
    controller.start();
    await waitFor(controller, s => s.view.phase === "presenting" && s.view.assignment.desiredGeneration === 4);
    expect(oldPoll.aborted).toBe(true);
    expect(handle).not.toHaveBeenCalled();
    const exchanges = calls.filter(c => c.key === "POST /player/signals:exchange");
    expect(exchanges).toHaveLength(1);
    expect(exchanges[0]?.auth).toBe("Bearer tok-1");
    expect(JSON.parse(String(exchanges[0]?.body))).toEqual({ generation: 3 });
    controller.stop();
  });

  it("drops a revoked credential and returns to pairing with a fresh claim", async () => {
    let claims = 0;
    const { controller, storage } = harness({
      "POST /claims": (init) => (++claims === 1 ? json(201, claim) : hang(init)),
      "GET /claims/claim-1": (init) => hang(init),
      "PUT /player/capabilities": () => json(204),
      "GET /player/assignment": () => json(401, { detail: "browser node credential is not valid" }),
    });
    storage.save(credential);
    const pairing = waitFor(controller, (snapshot) => snapshot.view.phase === "pairing");
    controller.start();
    await pairing;
    controller.stop();
    expect(storage.load()).toBeNull();
  });

  it("renews a credential past renewAfter and uses the new token", async () => {
    const renewed = { ...credential, token: "tok-2", renewAfter: "2026-12-01T00:00:00Z" };
    let polled = () => undefined as void;
    const assignmentPolled = new Promise<void>((resolve) => { polled = resolve; });
    const { controller, storage, calls } = harness({
      "POST /credentials:renew": () => json(200, renewed),
      "PUT /player/capabilities": () => json(204),
      "GET /player/assignment": (init) => { polled(); return hang(init); },
    }, () => Date.parse("2026-10-20T00:00:00Z"));
    storage.save(credential);
    controller.start();
    await assignmentPolled;
    controller.stop();
    expect(calls[0]).toMatchObject({ key: "POST /credentials:renew", auth: "Bearer tok-1" });
    expect(calls.find((call) => call.key === "GET /player/assignment")!.auth).toBe("Bearer tok-2");
    expect(storage.load()!.token).toBe("tok-2");
  });

  const webRelease = (web: { url: string; appAccess?: boolean; mediaId?: string }): ReleaseEnvelope => ({ ...release, payload: { presentation: { kind: "web", web }, artifacts: [] } });
  /** Presents a web release with remote input on and stops once the remote loop parks (event poll or app keep-alive sleep). */
  const presentWeb = async (web: { url: string; appAccess?: boolean; mediaId?: string }) => {
    let assignmentCalls = 0;
    let parked = () => undefined as void;
    const remoteParked = new Promise<void>((resolve) => { parked = resolve; });
    const { controller, storage, calls } = harness({
      "PUT /player/capabilities": () => json(204),
      "GET /player/assignment": (init) => (++assignmentCalls === 1 ? json(200, { ...assignment, remoteInput: true }, { etag: "\"a\"" }) : hang(init)),
      "GET /player/releases/release-1": () => json(200, webRelease(web)),
      "POST /player/app-tokens": () => json(201, { token: "app/1", expiresAt: "2026-10-04T12:00:00Z", apiUrl: "https://control.example/api/v1" }),
      "POST /player/remote-sessions": () => json(201, { sessionId: "rs-1", remoteUrl: "https://control.example/remote/rs-1", showQr: true, expiresAt: "2026-10-03T12:10:00Z" }),
      "GET /player/remote-sessions/rs-1/events": (init) => { parked(); return hang(init); },
    }, undefined, (_ms, signal) => { parked(); return new Promise((resolve) => signal.addEventListener("abort", () => resolve())); });
    storage.save(credential);
    controller.start();
    await remoteParked;
    controller.stop();
    const view = controller.snapshot.view;
    if (view.phase !== "presenting" || view.presentation.kind !== "web") throw new Error("not presenting web");
    return { presentation: view.presentation, keys: calls.map((call) => call.key), calls };
  };

  const fragment = "cuelight-token=app%2F1&cuelight-api=https%3A%2F%2Fcontrol.example%2Fapi%2Fv1";

  it("mints an app token for an app access page and leaves its remote events to the page", async () => {
    const { presentation, keys, calls } = await presentWeb({ url: "https://app.example/x", appAccess: true, mediaId: "media-7" });
    expect(presentation).toMatchObject({ appAccess: true, url: `https://app.example/x#${fragment}` });
    const mint = calls.find((call) => call.key === "POST /player/app-tokens")!;
    expect(mint.auth).toBe("Bearer tok-1");
    expect(JSON.parse(String(mint.body))).toEqual({ mediaId: "media-7" });
    expect(keys).toContain("POST /player/remote-sessions");
    expect(keys).not.toContain("GET /player/remote-sessions/rs-1/events");
    expect(keys).not.toContain("POST /player/signals:exchange");
  });

  it("remints the app token on a generation refresh without changing the browser credential", async () => {
    let polls = 0, mints = 0;
    const { controller, storage, calls } = harness({
      "PUT /player/capabilities": () => json(204),
      "GET /player/assignment": init => ++polls <= 2
        ? json(200, { ...assignment, id: `id-${polls}`, desiredGeneration: polls }, { etag: `"${polls}"` })
        : hang(init),
      "GET /player/releases/release-1": () => json(200, webRelease({ url: "https://app.example/guide", appAccess: true, mediaId: "guide" })),
      "POST /player/app-tokens": () => json(201, { token: `app-${++mints}`, apiUrl: "https://control.example/api/v1" }),
    });
    storage.save(credential);
    controller.start();
    await waitFor(controller, s => s.view.phase === "presenting" && s.view.assignment.desiredGeneration === 2);
    controller.stop();
    expect(controller.snapshot.view).toMatchObject({ presentation: { url: expect.stringContaining("cuelight-token=app-2&") } });
    expect(calls.filter(c => c.key === "POST /player/app-tokens").map(c => c.auth)).toEqual(["Bearer tok-1", "Bearer tok-1"]);
    expect(storage.load()?.token).toBe(credential.token);
  });

  it("rotates an app's QR before expiry and recovers after control loses the session", async () => {
    const start = Date.parse("2026-10-03T12:00:00Z");
    let now = start;
    let polls = 0;
    let creates = 0;
    let probes = 0;
    const { controller, storage } = harness({
      "PUT /player/capabilities": () => json(204),
      "GET /player/assignment": (init) => ++polls === 1 ? json(200, { ...assignment, remoteInput: true, showQr: true }) : hang(init),
      "GET /player/releases/release-1": () => json(200, webRelease({ url: "https://app.example/", mediaId: "m", appAccess: true })),
      "POST /player/app-tokens": () => json(201, { token: "a", apiUrl: "https://control.example/api/v1" }),
      "POST /player/remote-sessions": () => json(201, { sessionId: `rs-${++creates}`, remoteUrl: `https://control.example/remote/${creates}`, showQr: true, expiresAt: new Date(now + 600000).toISOString() }),
      "GET /player/remote-sessions/rs-1/events": () => json(200, { events: [], nextSequence: 0 }),
      "GET /player/remote-sessions/rs-2/events": () => { probes++; return json(410); },
    }, () => now, async (ms) => { now += ms; });
    storage.save(credential);
    const renewed = waitFor(controller, (snapshot) => snapshot.remote?.sessionId === "rs-3");
    controller.start();
    await renewed;
    controller.stop();
    expect(probes).toBe(1);
    expect(now - start).toBeLessThan(600000);
    expect(controller.snapshot.remote?.remoteUrl).toBe("https://control.example/remote/3");
  });

  it("keeps existing fragment params and replaces stale app token params", async () => {
    const { presentation } = await presentWeb({ url: "https://app.example/x?q=1#view=grid&cuelight-token=old&cuelight-api=old", appAccess: true, mediaId: "media-7" });
    expect(presentation.url).toBe(`https://app.example/x?q=1#view=grid&${fragment}`);
  });

  it("shows other web pages unchanged without minting and forwards their remote events", async () => {
    const url = "https://other.example/page#view=grid";
    const { presentation, keys } = await presentWeb({ url });
    expect(presentation).toMatchObject({ appAccess: false, url });
    expect(keys).not.toContain("POST /player/app-tokens");
    expect(keys).toContain("GET /player/remote-sessions/rs-1/events");
  });

  it("defers the reload for a new control version while pairing, and reloads once per version", async () => {
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
    const session = new Map<string, string>();
    vi.stubGlobal("sessionStorage", { getItem: (key: string) => session.get(key) ?? null, setItem: (key: string, value: string) => { session.set(key, value); } });
    try {
      const reloads: string[] = [];
      const sleeps: (() => void)[] = [];
      const sleep = () => new Promise<void>((resolve) => { sleeps.push(resolve); });
      let claimed = false;
      const versioned = (status: number, body?: unknown) => json(status, body, { "x-cuelight-version": "0.3.0" });
      const routes: Record<string, Route> = {
        "POST /claims": () => versioned(201, claim),
        "GET /claims/claim-1": () => versioned(200, claimed ? { status: "claimed", credential } : { status: "pending" }),
        "PUT /player/capabilities": () => versioned(204),
        "GET /player/assignment": () => versioned(404, { detail: "no assignment" }),
      };
      const { controller } = harness(routes, undefined, sleep, { reloadDelayMs: 1000, reload: () => { reloads.push(controller.snapshot.view.phase); } });
      const pairing = waitFor(controller, (snapshot) => snapshot.view.phase === "pairing");
      controller.start();
      await pairing;
      await vi.advanceTimersByTimeAsync(5000);
      expect(reloads).toEqual([]);

      claimed = true;
      const idle = waitFor(controller, (snapshot) => snapshot.view.phase === "idle");
      sleeps.splice(0).forEach((resolve) => resolve());
      await idle;
      await vi.advanceTimersByTimeAsync(1000);
      expect(reloads).toEqual(["idle"]);
      controller.stop();

      // The reloaded page still sees 0.3.0 (say control serves an older build): it stays put.
      const again = harness(routes, undefined, sleep, { reloadDelayMs: 1000, reload: () => { reloads.push("again"); } });
      again.storage.save(credential);
      const polled = waitFor(again.controller, (snapshot) => snapshot.view.phase === "idle");
      again.controller.start();
      await polled;
      await vi.advanceTimersByTimeAsync(5000);
      again.controller.stop();
      expect(reloads).toEqual(["idle"]);
    } finally {
      vi.unstubAllGlobals();
      vi.useRealTimers();
    }
  });

  it("reports the Android shell's version and hands it a newer APK once", async () => {
    const installs: string[] = [];
    let assignmentCalls = 0;
    let thirdPoll = () => undefined as void;
    const polledThrice = new Promise<void>((resolve) => { thirdPoll = resolve; });
    const software = { version: "0.3.0", manifestUrl: "/m", artifactsBaseUrl: "/a/", apkUrl: "https://control.example/updates/0.3.0/Cuelight-0.3.0-android.apk", apkSha256: "b".repeat(64) };
    const softwareOnly = { id: "", nodeId: "node-1", releaseId: "", releaseDigest: "", desiredGeneration: 0, software };
    const { controller, storage, calls } = harness({
      "PUT /player/capabilities": () => json(204),
      "GET /player/assignment": (init) => {
        assignmentCalls += 1;
        if (assignmentCalls <= 2) return json(200, softwareOnly, { etag: `"assignment-0-sw-${assignmentCalls}"` });
        thirdPoll();
        return hang(init);
      },
    }, undefined, undefined, { android: { appVersion: () => "0.2.0", installUpdate: (body) => { installs.push(body); return true; } } });
    storage.save(credential);
    controller.start();
    await polledThrice;
    controller.stop();
    expect(JSON.parse(String(calls.find((call) => call.key === "PUT /player/capabilities")!.body))).toMatchObject({ softwareVersion: "0.2.0", updateMethod: "android" });
    expect(installs.map((body) => JSON.parse(body))).toEqual([{ version: "0.3.0", apkUrl: software.apkUrl, apkSha256: software.apkSha256 }]);
    expect(calls.some((call) => call.key.startsWith("GET /player/releases"))).toBe(false);
    expect(controller.snapshot.view.phase).toBe("idle");
  });

  it("relays the targeted Android installer failure, replaying an unacknowledged event across restart", async () => {
    const events = new EventTarget();
    vi.stubGlobal("window", events);
    const software = { version: "0.3.0", apkUrl: "/updates/app.apk", apkSha256: "a".repeat(64) };
    const send = (status: string, version: string, message = "") =>
      events.dispatchEvent(new CustomEvent("cuelight-android-update", { detail: { status, version, message } }));
    const installUpdate = vi.fn(() => true);
    let attempts = 0;
    const { controller, storage, calls } = harness({
      "PUT /player/capabilities": () => json(204),
      "GET /player/assignment": (init) => installUpdate.mock.calls.length ? hang(init) : json(200, { software }),
      "POST /player/events:append": () => ++attempts === 1 ? json(503) : json(200, { epoch: credential.eventEpoch, acknowledgedThrough: 1 }),
    }, undefined, undefined, { android: { appVersion: () => "0.2.0", installUpdate } });
    try {
      storage.save(credential);
      controller.start();
      await vi.waitFor(() => expect(installUpdate).toHaveBeenCalledOnce());
      send("confirming", software.version);
      send("failed", "0.2.1", "wrong version");
      send("failed", software.version, "package signature mismatch");
      await vi.waitFor(() => expect(attempts).toBe(1));
      controller.stop();
      send("failed", software.version, "after stop");
      expect(storage.loadEvents()?.pending).toHaveLength(1);
      controller.start();
      await vi.waitFor(() => expect(storage.loadEvents()?.pending).toHaveLength(0));
      const posts = calls.filter((call) => call.key === "POST /player/events:append");
      expect(posts).toHaveLength(2);
      expect(posts[0]).toEqual(posts[1]);
      expect(posts[0]?.auth).toBe("Bearer tok-1");
      expect(JSON.parse(String(posts[0]?.body))).toMatchObject({ epoch: "epoch", events: [{
        id: expect.stringMatching(/^[0-9a-f-]{36}$/), epoch: "epoch", sequence: 1,
        type: "software.update.failed", data: { version: "0.3.0", error: "package signature mismatch" },
      }] });
    } finally {
      controller.stop();
      vi.unstubAllGlobals();
    }
  });

  it("polls placements for a composition, expires overlays locally while offline, and leaves the presentation untouched", async () => {
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
    try {
      let monotonic = 5000;
      let assignmentCalls = 0;
      let placementCalls = 0;
      let offline = () => undefined as void;
      const wentOffline = new Promise<void>((resolve) => { offline = resolve; });
      const placementSnapshot = { revision: "12", assignmentId: "as-1", serverTime: "2026-10-03T12:00:00Z", placements: [
        { id: "pl-1", nodeId: "node-1", assignmentId: "as-1", zoneId: "lower", content: { kind: "text", text: "<b>Doors open</b>" }, createdBy: "agent", createdAt: "2026-10-03T11:59:50Z", expiresAt: "2026-10-03T12:00:30Z" },
      ] };
      const { controller, storage, calls } = harness({
        "PUT /player/capabilities": () => json(204),
        "GET /player/assignment": (init) => (++assignmentCalls === 1 ? json(200, { ...assignment, presentationKind: "composition" }, { etag: "\"c\"" }) : hang(init)),
        "GET /player/releases/release-1": () => json(200, compositionRelease),
        "GET /player/placements": () => {
          if (++placementCalls === 1) return json(200, placementSnapshot);
          offline();
          return Promise.reject(new TypeError("network down"));
        },
        // The local wall clock is an hour off; only serverTime and the monotonic clock matter.
      }, () => Date.parse("2026-10-03T13:00:00Z"), (_ms, signal) => new Promise((resolve) => signal.addEventListener("abort", () => resolve())), { monotonicNow: () => monotonic });
      storage.save(credential);
      const shown = waitFor(controller, (snapshot) => snapshot.overlays.length === 1);
      controller.start();
      await shown;
      await wentOffline;
      const view = controller.snapshot.view;
      expect(controller.snapshot.overlays[0]).toMatchObject({ id: "pl-1", zoneId: "lower", content: { kind: "text", text: "<b>Doors open</b>" } });
      const polls = calls.filter((call) => call.key === "GET /player/placements");
      expect(polls.map((call) => call.auth)).toEqual(["Bearer tok-1", "Bearer tok-1"]);
      expect(polls[0]!.url).not.toContain("after=");
      expect(polls[1]!.url).toContain("after=12");

      monotonic += 29999;
      await vi.advanceTimersByTimeAsync(29999);
      expect(controller.snapshot.overlays).toHaveLength(1);
      monotonic += 1;
      await vi.advanceTimersByTimeAsync(1);
      expect(controller.snapshot.overlays).toEqual([]);
      // The base layers are never re-presented, so the renderer keeps their frames mounted.
      expect(controller.snapshot.view).toBe(view);
      controller.stop();
    } finally {
      vi.useRealTimers();
    }
  });
  it("keeps receiving placements when credential renewal invalidates a concurrent poll", async () => {
    let now = Date.parse("2026-10-03T12:00:00Z");
    let assignments = 0;
    let delivered = false;
    const renewed = { ...credential, token: "tok-2", renewAfter: "2026-12-01T00:00:00Z" };
    const { controller, storage } = harness({
      "PUT /player/capabilities": () => json(204),
      "GET /player/assignment": (init) => ++assignments === 1 ? json(200, { ...assignment, presentationKind: "composition" }) : hang(init),
      "GET /player/releases/release-1": () => json(200, compositionRelease),
      "POST /credentials:renew": () => json(200, renewed),
      "GET /player/placements": (init) => {
        const token = (init.headers as Record<string, string>).authorization;
        if (token !== "Bearer tok-2") {
          now = Date.parse("2026-10-20T12:00:00Z");
          return json(401, { detail: "old token rotated" });
        }
        if (delivered) return hang(init);
        delivered = true;
        return json(200, { revision: "1", assignmentId: "as-1", serverTime: "2026-10-20T12:00:00Z", placements: [
          { id: "after-renewal", nodeId: "node-1", assignmentId: "as-1", zoneId: "lower", content: { kind: "text", text: "Still receiving" }, createdBy: "agent", createdAt: "2026-10-20T12:00:00Z", expiresAt: "2026-10-20T12:01:00Z" },
        ] });
      },
    }, () => now);
    storage.save(credential);
    const shown = waitFor(controller, (snapshot) => snapshot.overlays.some((overlay) => overlay.id === "after-renewal"));
    controller.start();
    try {
      await shown;
      expect(storage.load()!.token).toBe("tok-2");
      expect(controller.snapshot.view.phase).toBe("presenting");
    } finally {
      controller.stop();
    }
  });

  it("rotates composition URLs on early parent renewal, including current and late placements", async () => {
    let now = Date.parse(credential.renewAfter) - 1000;
    let assignments = 0;
    let placements = 0;
    let continueAssignment!: (response: Response) => void;
    let latePlacement!: (response: Response) => void;
    const snapshot = (id: string, revision: string) => ({ revision, assignmentId: "as-1", serverTime: "2026-10-03T12:00:00Z", placements: [
      { id, nodeId: "node-1", assignmentId: "as-1", zoneId: "lower", content: { kind: "media", mediaId: "m-1", artifactDigest: DIGEST, mediaType: "image/png" }, createdBy: "agent", createdAt: "2026-10-03T12:00:00Z", expiresAt: "2026-10-03T12:02:00Z" },
    ] });
    const { controller, storage, calls } = harness({
      "PUT /player/capabilities": () => json(204),
      "GET /player/assignment": (init) => {
        assignments += 1;
        if (assignments === 1) return json(200, { ...assignment, presentationKind: "composition" });
        if (assignments === 2) return new Promise<Response>((resolve) => { continueAssignment = resolve; });
        return hang(init);
      },
      "GET /player/releases/release-1": () => json(200, compositionRelease),
      "POST /credentials:renew": () => json(200, { ...credential, token: "tok-2", renewAfter: "2026-12-01T00:00:00Z" }),
      "POST /media-tokens": (init) => json(200, {
        token: (init.headers as Record<string, string>).authorization === "Bearer tok-1" ? "cm1.page" : "cm1.fresh",
        expiresInSeconds: 7200,
      }),
      "GET /player/placements": (init) => {
        placements += 1;
        if (placements === 1) return json(200, snapshot("cached", "1"));
        if (placements === 2) return new Promise<Response>((resolve) => { latePlacement = resolve; });
        return hang(init);
      },
    }, () => now);
    storage.save(credential);
    const first = waitFor(controller, (state) => state.overlays.some((overlay) => overlay.id === "cached"));
    controller.start();
    try {
      await first;
      const view = controller.snapshot.view;
      if (view.phase !== "presenting" || view.presentation.kind !== "composition") throw new Error("not presenting");
      const overlay = controller.snapshot.overlays[0]!;
      expect(overlay.content).toMatchObject({ url: expect.stringContaining("access_token=cm1.page") });
      now += 1000;
      continueAssignment(json(304));
      await vi.waitFor(() => expect(assignments).toBe(3));
      expect(calls.filter((call) => call.key === "POST /media-tokens")[1]).toMatchObject({
        auth: "Bearer tok-2", body: "{}",
      });
      expect(calls.filter((call) => call.key === "GET /player/releases/release-1")).toHaveLength(1);
      const current = controller.snapshot.view;
      if (current.phase !== "presenting" || current.presentation.kind !== "composition") throw new Error("lost presentation");
      expect(current.assignment).toBe(view.assignment);
      expect(current.presentation.composition.layers[1]!.content).toMatchObject({ url: expect.stringContaining("access_token=cm1.fresh") });
      expect(controller.snapshot.overlays[0]).toMatchObject({
        id: overlay.id, deadline: overlay.deadline, content: { url: expect.stringContaining("access_token=cm1.fresh") },
      });
      const arrived = waitFor(controller, (state) => state.overlays.some((overlay) => overlay.id === "late"));
      latePlacement(json(200, snapshot("late", "2")));
      await arrived;
      expect(controller.snapshot.overlays[0]!.content).toMatchObject({ url: expect.stringContaining("access_token=cm1.fresh") });
    } finally {
      controller.stop();
    }
  });
});

describe("presentation mapping", () => {
  it("maps a composition bottom to top with the lowest web layer as the only interactive one", () => {
    const mapped = toPresentation(compositionRelease, (digest) => `/media/${digest}`);
    if (mapped.kind !== "composition") throw new Error(`not a composition: ${JSON.stringify(mapped)}`);
    expect(mapped.composition.layers.map((layer) => `${layer.id}:${layer.interactive}:${layer.content ? layer.content.kind : "empty"}`)).toEqual(["base:true:web", "logo:false:media", "lower:false:empty"]);
    expect(mapped.composition.layers[1]!.content).toMatchObject({ url: `/media/${DIGEST}`, element: "image", muted: true, fit: "fit" });
    const outside = withLayers([{ ...compositionLayers[0]!, width: 1921 }]);
    expect(toPresentation(outside, (digest) => digest)).toMatchObject({ kind: "unsupported", presentationKind: "composition" });
    const userinfo = withLayers([{ ...compositionLayers[0]!, content: { kind: "web", url: "https://user:pass@skylight.example/" } }]);
    expect(toPresentation(userinfo, (digest) => digest)).toMatchObject({ kind: "unsupported", presentationKind: "composition" });
  });

  it("keeps web URLs and maps schedule web items alongside media items", () => {
    const web = toPresentation({ ...release, payload: { ...release.payload, presentation: { kind: "web", web: { url: "https://example.com/" } } } }, (digest) => digest);
    expect(web).toMatchObject({ kind: "web", url: "https://example.com/", appAccess: false });
    const playback = { fit: "fit" as const, loop: false, muted: true, volume: 0, orientation: 0 };
    const schedule = toPresentation({ ...release, payload: { ...release.payload, presentation: { kind: "media-schedule", mediaSchedule: { timezone: "UTC", items: [
      { ...playback, id: "page", startsAt: "2026-10-03T12:01:00Z", endsAt: "2026-10-03T12:02:00Z", web: { url: "https://example.com/page" } },
      { ...playback, id: "clip", startsAt: "2026-10-03T12:00:00Z", endsAt: "2026-10-03T12:01:00Z", artifactDigest: DIGEST, mediaType: "video/mp4" },
    ] } } } }, (digest) => `/media/${digest}`);
    if (schedule.kind !== "media-schedule") throw new Error("not a schedule");
    expect(schedule.items.map((item) => (isWebItem(item) ? `web ${item.webUrl}` : `media ${item.url}`))).toEqual([`media /media/${DIGEST}`, "web https://example.com/page"]);
  });

  it("selects the airing schedule item with start-inclusive, end-exclusive bounds", () => {
    const item = (id: string, startsAt: number, endsAt: number): MediaItem => ({ id, url: id, mediaType: "image/png", element: "image", fit: "fit", loop: false, muted: true, volume: 0, orientation: 0, startsAt, endsAt });
    const items = [item("a", 100, 200), item("b", 200, 300)];
    expect(scheduledItem(items, 99)).toBeNull();
    expect(scheduledItem(items, 100)!.id).toBe("a");
    expect(scheduledItem(items, 200)!.id).toBe("b");
    expect(scheduledItem(items, 300)).toBeNull();
    expect(nextScheduleChange(items, 150)).toBe(50);
    expect(nextScheduleChange(items, 300)).toBeNull();
  });
});
