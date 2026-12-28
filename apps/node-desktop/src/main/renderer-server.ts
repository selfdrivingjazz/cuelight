import { type BrowserWindow, nativeImage, WebContentsView } from "electron";
import { randomBytes, randomUUID, timingSafeEqual } from "node:crypto";
import { createServer, type IncomingMessage, type ServerResponse } from "node:http";
import { isIP } from "node:net";
import path from "node:path";
import QRCode from "qrcode";
import { isVersion } from "../shared/version";
import { AppAssetDocument, type AssetEndpoint, assetEndpoint, assetPreferences, supportsAppAssets } from "./app-assets";
import { AppWatchdog, type WatchdogTiming, watchdogTiming } from "./app-watchdog";
import { blendInto, parseComposition, parsePlacements } from "./composition-model";
import { CompositionStage } from "./composition-stage";
import { watchAppRenderer } from "./kiosk";
import type { NetworkTunnel } from "./tunnel";
import { PointerGlow } from "./pointer-glow";
import { mapRemoteEvent, parseInputBody, parseRemoteBody, prepareAppLaunch, remoteQrLayout, webURL, type InputAction, type Point } from "./remote-input";

type OutputKind = "bridge" | "web" | "composition";

type ScreenPreferences = { galleryMode: boolean; uiScale: string };

interface ManagedOutput {
  id: string;
  kind: OutputKind;
  origin: string;
  appContext?: boolean;
  qr?: string;
  /** Reported dead so the sidecar relaunches it; its picture stays until then. */
  silent?: boolean;
}

/** One app document's reports. A staged document keeps its own until it is committed. */
interface AppLaunch {
  view: WebContentsView;
  control: string;
  page: URL;
  key: string;
  committed: boolean;
  /** Control accepted a report while the document was still staged. */
  reported?: boolean;
  /** Where the last accepted report went, up to `/app`. */
  reportBase?: string;
}

interface PendingApp {
  view?: WebContentsView;
  overlay?: WebContentsView;
  assets?: AppAssetDocument;
  launch?: AppLaunch;
}

/** The desktop side a membership's renderer endpoint reports to. */
export interface OutputHost {
  /** Window for this membership's display, created on demand. */
  window(): BrowserWindow;
  display(): Electron.Display;
  /** The output was created, replaced, or removed. */
  outputChanged(): void;
  /** The sidecar accepted a new assignment (`changedAt` in ms). */
  assignmentChanged(changedAt: number): void;
  /** Whether the display currently shows another network. */
  standby(): boolean;
  /** Queues an app update from a verified feed directory; returns an error message to reject. */
  softwareUpdate(version: string, feedDir: string): string | undefined;
  /** Physical Escape on the output. */
  returnToControls(): void;
}

/**
 * How long a closed output's last frame stays up waiting for its replacement.
 * The player closes the old window before opening the next, so without this
 * every switch would briefly hide the output and show the desktop.
 */
const handoverMs = 3000;
let sequence = 0;
/** Process-wide monotonic counter ordering outputs and assignment reports. */
export function nextSequence(): number { return ++sequence; }

/**
 * One membership's loopback renderer endpoint (own port and bearer token) and
 * the output views it drives inside its display's window.
 */
export class RendererServer {
  readonly token = randomBytes(32).toString("base64url");
  /** Sequence of the current output's creation (see arbiter). */
  outputSeq?: number;
  private server = createServer((request, response) => void this.handle(request, response));
  private baseUrl?: string;
  private host?: BrowserWindow;
  private view?: WebContentsView;
  private viewKind?: OutputKind | "app";
  private assets?: AppAssetDocument;
  private pendingApp?: PendingApp;
  private appSlot = 0;
  private assignment?: string;
  waitingForLaunch = supportsAppAssets;
  private overlay?: WebContentsView;
  /** The composition output's layer views, when the output is a composition. */
  private stage?: CompositionStage;
  private readonly glow = new PointerGlow();
  private injecting = false;
  private readonly cursor: Point = { x: 0, y: 0 };
  private output?: ManagedOutput;
  private onAir = false;
  private preferences: ScreenPreferences = { galleryMode: false, uiScale: "auto" };
  private sentScreenContext?: string;
  /** Set while a closed output's frame is held for a replacement (see handoverMs). */
  private handover?: NodeJS.Timeout;
  private readonly watchdog: AppWatchdog;
  private watchdogTick?: NodeJS.Timeout;
  /** The committed app document, when it has control access. */
  private live?: AppLaunch;
  /** Start times of report requests still in flight. */
  private readonly reportsInFlight = new Map<number, number>();

  constructor(private readonly delegate: OutputHost, private readonly webPartition: string, private readonly tunnel?: NetworkTunnel, private readonly timing: WatchdogTiming = watchdogTiming) {
    this.watchdog = new AppWatchdog(timing);
  }

  async start(): Promise<string> {
    if (this.baseUrl) return this.baseUrl;
    await new Promise<void>((resolve, reject) => {
      this.server.once("error", reject);
      this.server.listen(0, "127.0.0.1", () => resolve());
    });
    const address = this.server.address();
    if (!address || typeof address === "string") throw new Error("renderer server did not bind TCP");
    this.baseUrl = `http://127.0.0.1:${address.port}`;
    this.watchdogTick = setInterval(() => void this.checkApp(), this.timing.tickMs);
    return this.baseUrl;
  }

  private async checkApp(): Promise<void> {
    const output = this.output;
    const live = this.live;
    if (!output?.appContext || output.silent || this.pendingApp || this.viewKind !== "app" || live?.view !== this.view || !live) return;
    if (await this.watchdog.silent(this.onAir, () => this.reachable(live)) && this.output === output) output.silent = true;
  }

  /** Whether relaunching could work: control answers and the app page would load. */
  private async reachable(launch: AppLaunch): Promise<boolean> {
    const session = launch.view.webContents.session;
    const get = async (url: string, init?: RequestInit) => {
      const response = await session.fetch(url, { ...init, cache: "no-store", signal: AbortSignal.timeout(5000) });
      await response.body?.cancel();
      return response;
    };
    try {
      // Ask along the path reports take, which may be all the app can use to
      // reach control. A made-up bearer makes a relay ask control to refuse it.
      const [control, page] = await Promise.all([
        get(`${launch.reportBase ?? `${launch.control}/app`}/signals:sequence`, { headers: { Authorization: "Bearer reachability-probe" }, credentials: "omit" }),
        get(launch.page.href),
      ]);
      return control.status < 500 && control.status !== 429 && page.ok;
    } catch {
      return false;
    }
  }

  /** Watches the reports an app document with control access sends, before it loads. */
  private watchReports(view: WebContentsView, target: URL): AppLaunch | undefined {
    const api = new URLSearchParams(target.hash.slice(1)).get("cuelight-api")?.replace(/\/+$/, "");
    if (!api || !webURL(api)) return;
    const page = new URL(target.origin + target.pathname + target.search);
    const key = `${this.assignment} ${target.origin}${target.pathname}`;
    const launch: AppLaunch = { view, control: api, page, key, committed: false, reportBase: this.live?.key === key ? this.live.reportBase : undefined };
    // The launch being staged and the live one may share a session, so each
    // replacement of the listeners still serves both.
    const staged = () => this.pendingApp?.launch;
    const report = (details: { webContentsId?: number; method: string; url: string }) => {
      const owner = [this.live, staged(), launch].find((candidate) => candidate && !candidate.view.webContents.isDestroyed() && candidate.view.webContents.id === details.webContentsId);
      const url = webURL(details.url);
      if (!owner || details.method !== "POST" || !url?.pathname.endsWith("/app/signals:exchange")) return;
      // An app reports to control directly, or through a relay on its own origin.
      return url.origin === new URL(owner.control).origin || url.origin === owner.page.origin ? { owner, url } : undefined;
    };
    const filter = { urls: ["*://*/*app/signals:exchange"] };
    const sent = this.reportsInFlight;
    const webRequest = view.webContents.session.webRequest;
    webRequest.onSendHeaders(filter, (details) => {
      if (report(details)) sent.set(details.id, performance.now());
    });
    webRequest.onErrorOccurred(filter, (details) => {
      const started = sent.get(details.id);
      sent.delete(details.id);
      if (!report(details)?.owner.committed) return;
      if (details.error !== "net::ERR_ABORTED") this.watchdog.failed();
      else if (started !== undefined) this.watchdog.cancelled(performance.now() - started);
    });
    webRequest.onCompleted(filter, (details) => {
      sent.delete(details.id);
      const match = report(details);
      if (!match) return;
      const { owner, url } = match;
      const status = details.statusCode;
      if (status >= 200 && status < 300) {
        owner.reportBase = url.origin + url.pathname.slice(0, -"/signals:exchange".length);
        if (owner.committed) this.watchdog.reported();
        else owner.reported = true;
      // A missing endpoint sends an app to its legacy route; that is no failure.
      } else if (owner.committed && status !== 404 && status !== 405) this.watchdog.failed();
    });
    return launch;
  }

  /** The staged document loaded: its reports are the ones that count now. */
  private commitReports(launch: AppLaunch | undefined): void {
    this.live = launch;
    if (!launch) return;
    launch.committed = true;
    this.watchdog.watch(launch.key);
    if (launch.reported) this.watchdog.reported();
  }

  hasOutput(): boolean { return Boolean(this.output) || this.handover !== undefined; }

  private endHandover(): void {
    if (this.handover === undefined) return;
    clearTimeout(this.handover);
    this.handover = undefined;
  }

  /** Moves this membership's views into `window` (its display's output window). */
  attach(window: BrowserWindow): void {
    if (this.host === window && !window.isDestroyed()) return;
    this.detach();
    this.host = window;
    this.stage?.attach(window);
    if (this.view) window.contentView.addChildView(this.view);
    // Added after the output so it stacks on top.
    if (this.overlay) window.contentView.addChildView(this.overlay);
    if (this.view) this.glow.attach(window);
    this.layout();
  }

  /** Standby views stay loaded but hidden and muted, so switching back is instant. */
  setOnAir(onAir: boolean): void {
    this.onAir = onAir;
    if (this.view && !this.view.webContents.isDestroyed()) {
      this.view.setVisible(onAir);
      this.view.webContents.setAudioMuted(!onAir);
    }
    this.overlay?.setVisible(onAir && Boolean(this.output?.qr));
    if (!onAir) this.glow.hide();
    this.stage?.setOnAir(onAir);
  }

  focus(): void {
    if (this.stage) {
      this.stage.focus();
      return;
    }
    if (this.onAir && this.view && !this.view.webContents.isDestroyed()) this.view.webContents.focus();
  }

  layout(): void {
    if (!this.host || this.host.isDestroyed()) return;
    const { width, height } = this.host.getContentBounds();
    this.view?.setBounds({ x: 0, y: 0, width, height });
    if (this.overlay) {
      const { sizePx, heightPx, marginPx } = remoteQrLayout(width, height);
      this.overlay.setBounds({ x: Math.max(0, width - sizePx - marginPx), y: Math.max(0, height - heightPx - marginPx), width: sizePx, height: heightPx });
    }
    this.stage?.layout();
    this.publishScreenContext();
  }

  private displayMetrics() {
    const output = this.delegate.display();
    const bounds = this.host && !this.host.isDestroyed() ? this.host.getContentBounds() : output.bounds;
    return {
      viewportWidth: bounds.width,
      viewportHeight: bounds.height,
      devicePixelRatio: output.scaleFactor,
      outputWidth: Math.round(output.size.width * output.scaleFactor),
      outputHeight: Math.round(output.size.height * output.scaleFactor),
      deviceClass: "electron",
    };
  }

  private screenContext(showQr = Boolean(this.output?.qr)) {
    const display = this.displayMetrics();
    const remoteQr = showQr ? remoteQrLayout(display.viewportWidth, display.viewportHeight) : undefined;
    return JSON.stringify({ version: 1, ...this.preferences, display, remoteQr });
  }

  publishScreenContext(force = false): void {
    const output = this.output;
    const contents = this.view?.webContents;
    if (!output?.appContext || !contents || contents.isDestroyed()) return;
    const context = this.screenContext();
    if (!force && this.sentScreenContext === context) return;
    this.sentScreenContext = context;
    const origin = JSON.stringify(output.origin);
    // Only the assigned origin receives context, even during a redirect.
    void contents.executeJavaScript(`if (location.origin === ${origin}) window.postMessage({type:"cuelight:screen-context",context:${context}}, ${origin});`).catch(() => {});
  }

  /** The sidecar stopped: drop its output. */
  closeWindows(): void {
    this.cancelPendingApp();
    const had = this.hasOutput();
    this.endHandover();
    this.output = undefined;
    this.outputSeq = undefined;
    this.setOnAir(false);
    this.waitingForLaunch = supportsAppAssets;
    this.assignment = undefined;
    if (this.assets) this.destroyView();
    if (this.view && !this.view.webContents.isDestroyed()) void this.view.webContents.loadURL("about:blank");
    if (this.overlay && !this.overlay.webContents.isDestroyed()) void this.overlay.webContents.loadURL("about:blank");
    this.closeStage();
    if (had) this.delegate.outputChanged();
  }

  async close(): Promise<void> {
    clearInterval(this.watchdogTick);
    this.cancelPendingApp();
    this.endHandover();
    this.output = undefined;
    this.destroyView();
    this.closeStage();
    this.glow.close();
    this.tunnel?.close();
    this.destroyOverlay();
    this.host = undefined;
    if (!this.server.listening) return;
    this.server.closeAllConnections();
    await new Promise<void>((resolve) => this.server.close(() => resolve()));
    this.baseUrl = undefined;
  }

  private detach(): void {
    if (this.host && !this.host.isDestroyed()) {
      if (this.view) this.host.contentView.removeChildView(this.view);
      if (this.overlay) this.host.contentView.removeChildView(this.overlay);
    }
    this.stage?.detach();
    this.glow.detach();
    this.host = undefined;
  }

  private destroyView(): void {
    this.assets?.close();
    this.assets = undefined;
    if (!this.view) return;
    if (this.host && !this.host.isDestroyed()) this.host.contentView.removeChildView(this.view);
    if (!this.view.webContents.isDestroyed()) this.view.webContents.close();
    this.view = undefined;
    this.viewKind = undefined;
  }

  private closeStage(): void {
    this.stage?.close();
    this.stage = undefined;
  }

  /** Loads a composition output; the previous output stays up until it is ready. */
  private async createComposition(id: string, body: Record<string, unknown>, response: ServerResponse): Promise<void> {
    const spec = parseComposition(body.composition);
    if (typeof spec === "string") return this.problem(response, 400, spec);
    this.cancelPendingApp();
    this.endHandover();
    this.assets?.close();
    this.output = { id, kind: "composition", origin: "" };
    const stage = new CompositionStage(spec, { webPartition: this.webPartition, tunnel: this.tunnel, returnToControls: () => this.delegate.returnToControls() });
    const window = this.delegate.window();
    if (this.host !== window || window.isDestroyed()) this.attach(window);
    stage.attach(window);
    try {
      await stage.load();
    } catch (error) {
      stage.close();
      if (this.output?.id === id) {
        this.output = undefined;
        this.outputSeq = undefined;
        this.delegate.outputChanged();
      }
      return this.problem(response, 502, error instanceof Error ? error.message : "composition load failed");
    }
    if (this.output?.id !== id) {
      // Replaced while loading.
      stage.close();
      return this.problem(response, 409, "renderer output was replaced");
    }
    this.closeStage();
    this.destroyView();
    this.overlay?.setVisible(false);
    this.glow.hide();
    this.stage = stage;
    this.waitingForLaunch = false;
    this.outputSeq = nextSequence();
    this.setOnAir(this.onAir);
    this.delegate.outputChanged();
    return this.json(response, 201, { id });
  }

  private createView(kind: OutputKind, appPreferences?: Electron.WebPreferences): WebContentsView {
    const view = new WebContentsView({
      webPreferences: {
        contextIsolation: true,
        nodeIntegration: false,
        sandbox: true,
        webSecurity: true,
        ...(appPreferences ?? (kind === "web" ? { partition: this.webPartition } : {})),
      },
    });
    view.setBackgroundColor("#000000");
    view.setVisible(false);
    view.webContents.setAudioMuted(true);
    view.webContents.setWindowOpenHandler(({ url }) => {
      // Web outputs have a single view: popups and target=_blank load in place.
      if (kind === "web" && webURL(url)) void view.webContents.loadURL(url);
      return { action: "deny" };
    });
    if (kind === "web") view.webContents.on("did-finish-load", () => {
      if (view === this.view) this.publishScreenContext(true);
    });
    view.webContents.on("will-navigate", (event, destination) => {
      if (kind === "web") {
        if (!webURL(destination)) event.preventDefault();
        return;
      }
      try {
        if (new URL(destination).origin !== this.output?.origin) event.preventDefault();
      } catch {
        event.preventDefault();
      }
    });
    view.webContents.on("before-input-event", (event, input) => {
      // Only physical Escape returns to controls; remote-injected Escape reaches the page.
      if (input.key === "Escape" && !this.injecting) {
        event.preventDefault();
        this.delegate.returnToControls();
      }
    });
    return view;
  }

  private mountView(kind: OutputKind | "app", view: WebContentsView): void {
    this.view = view;
    this.viewKind = kind;
    view.setVisible(this.onAir);
    view.webContents.setAudioMuted(!this.onAir);
    const window = this.delegate.window();
    if (this.host === window && !window.isDestroyed()) {
      window.contentView.addChildView(view);
      // Keep the overlay and glow above the replacement view.
      if (this.overlay) window.contentView.addChildView(this.overlay);
      this.glow.attach(window);
      this.layout();
    } else {
      this.attach(window);
    }
  }

  private ensureView(kind: OutputKind): WebContentsView {
    if (this.view && !this.view.webContents.isDestroyed() && this.viewKind === kind) return this.view;
    this.destroyView();
    const view = this.createView(kind);
    this.mountView(kind, view);
    return view;
  }

  private destroyOverlay(): void {
    if (!this.overlay) return;
    if (this.host && !this.host.isDestroyed()) this.host.contentView.removeChildView(this.overlay);
    if (!this.overlay.webContents.isDestroyed()) this.overlay.webContents.close();
    this.overlay = undefined;
  }

  private createOverlay(): WebContentsView {
    const overlay = new WebContentsView({
      webPreferences: { contextIsolation: true, nodeIntegration: false, sandbox: true, webSecurity: true, javascript: false },
    });
    overlay.setBackgroundColor("#00000000");
    overlay.setVisible(false);
    overlay.webContents.setWindowOpenHandler(() => ({ action: "deny" }));
    overlay.webContents.on("will-navigate", (event) => event.preventDefault());
    // The overlay is decorative; hand any focus straight back to the output page.
    overlay.webContents.on("focus", () => this.focus());
    return overlay;
  }

  private ensureOverlay(): WebContentsView {
    if (this.overlay && !this.overlay.webContents.isDestroyed()) return this.overlay;
    const overlay = this.overlay = this.createOverlay();
    if (this.host && !this.host.isDestroyed()) {
      this.host.contentView.addChildView(overlay);
      this.layout();
    }
    return overlay;
  }

  private async loadOverlay(remoteURL: string, overlay = this.ensureOverlay()): Promise<string> {
    const svg = await QRCode.toString(remoteURL, { type: "svg", margin: 4, errorCorrectionLevel: "M" });
    const html = `<!doctype html><meta charset="utf-8"><style>
      body{margin:0;overflow:hidden;pointer-events:none}
      div{border-radius:5vw;overflow:hidden;background:#101722;color:white;text-align:center;font:700 15vw/calc(100vh - 100vw) system-ui,sans-serif}
      svg{width:100vw;height:100vw;display:block}
    </style><div>Remote${svg}</div>`;
    const url = `data:text/html;charset=utf-8,${encodeURIComponent(html)}`;
    await overlay.webContents.loadURL(url);
    return url;
  }

  private cancelPendingApp(): void {
    const pending = this.pendingApp;
    if (!pending) return;
    this.pendingApp = undefined;
    pending.assets?.close();
    for (const view of [pending.view, pending.overlay]) {
      if (view && !view.webContents.isDestroyed()) view.webContents.close();
    }
  }

  private appRendererGone(view: WebContentsView): void {
    if (this.pendingApp?.view === view) {
      // Reject the outstanding navigation. stageApp owns the failed POST and
      // keeps the live fallback, even if the process died before first paint.
      if (!view.webContents.isDestroyed()) view.webContents.close();
      return;
    }
    if (this.view !== view) return; // already superseded
    // The next health check reports this ID missing. Only the sidecar reports
    // the release failure; it can now launch its last good output on this port.
    this.endHandover();
    this.output = undefined;
    this.outputSeq = undefined;
    this.destroyView();
    this.destroyOverlay();
    this.glow.hide();
    this.waitingForLaunch = supportsAppAssets;
    this.delegate.outputChanged();
  }

  /** A retry must not unload, mute, or change the QR of the healthy fallback.
   * Keep its window ID live until the candidate has committed a real page. */
  private async stageApp(output: ManagedOutput, target: URL, endpoint: AssetEndpoint | undefined, remoteURL: string | undefined, response: ServerResponse): Promise<void> {
    const pending: PendingApp = {};
    this.pendingApp = pending;
    response.once("close", () => {
      if (!response.writableEnded && this.pendingApp === pending) this.cancelPendingApp();
    });
    if (!this.output && supportsAppAssets) {
      this.waitingForLaunch = true;
      this.delegate.outputChanged();
    }

    // Alternate between two nonpersistent sessions. Clearing or registering a
    // protocol in the live app's partition would revoke its active readers.
    const slot = 1 - this.appSlot;
    const partition = `app-${slot}-${this.webPartition}`;
    try {
      let preferences: Electron.WebPreferences | undefined;
      if (endpoint) {
        preferences = await assetPreferences(partition);
        await this.tunnel?.prepare(partition);
        if (this.pendingApp !== pending) return this.problem(response, 409, "renderer output was replaced");
      }
      const view = pending.view = this.createView("web", preferences);
      if (new URLSearchParams(target.hash.slice(1)).get("cuelight-token")) {
        watchAppRenderer(view.webContents, () => this.appRendererGone(view));
      }
      const { width, height } = this.delegate.window().getContentBounds();
      view.setBounds({ x: 0, y: 0, width, height });
      if (remoteURL) {
        pending.overlay = this.createOverlay();
        output.qr = await this.loadOverlay(remoteURL, pending.overlay);
        if (this.pendingApp !== pending) return this.problem(response, 409, "renderer output was replaced");
      }
      prepareAppLaunch(target, this.screenContext(Boolean(output.qr)));
      if (endpoint) pending.assets = new AppAssetDocument(view.webContents, target, endpoint);
      pending.launch = this.watchReports(view, target);
      let failed = false;
      view.webContents.once("did-navigate", (_event, _url, status) => { failed = status >= 400; });
      await view.webContents.loadURL(target.href);
      if (this.pendingApp !== pending) return this.problem(response, 409, "renderer output was replaced");
      if (failed || view.webContents.isDestroyed() || view.webContents.isCrashed() || (pending.assets && !pending.assets.active())) throw new Error("app launch failed");
    } catch {
      if (this.pendingApp !== pending) return this.problem(response, 409, "renderer output was replaced");
      this.cancelPendingApp();
      return this.problem(response, 502, "renderer load failed");
    }

    this.pendingApp = undefined;
    this.endHandover();
    this.destroyView();
    this.destroyOverlay();
    this.closeStage();
    this.output = output;
    this.assets = pending.assets;
    this.commitReports(pending.launch);
    this.appSlot = slot;
    this.overlay = pending.overlay;
    this.sentScreenContext = undefined;
    this.cursor.x = this.cursor.y = 0;
    this.glow.hide();
    // Even without an asset grant, this app's crash policy must not transfer
    // to a later ordinary web assignment.
    this.mountView("app", pending.view);
    this.waitingForLaunch = false;
    this.outputSeq = nextSequence();
    this.setOnAir(this.onAir);
    this.delegate.outputChanged();
    return this.json(response, 201, { id: output.id });
  }

  private async captureOutput(): Promise<Buffer> {
    const overlay = this.output?.qr ? this.overlay : undefined;
    if (this.stage) return this.stage.capture(overlay);
    const view = this.view!;
    const image = await view.webContents.capturePage();
    if (!overlay || image.isEmpty()) return image.toPNG();
    // capturePage sees only its own view. Composite the actual QR surface
    // at the screenshot's pixel scale, not the display's logical resolution.
    const { width, height } = image.getSize();
    const scale = width / view.getBounds().width;
    const bounds = overlay.getBounds();
    const rect = {
      x: Math.round(bounds.x * scale), y: Math.round(bounds.y * scale),
      width: Math.round(bounds.width * scale), height: Math.round(bounds.height * scale),
    };
    const qr = (await overlay.webContents.capturePage()).resize({ width: rect.width, height: rect.height });
    const canvas = image.toBitmap();
    blendInto(canvas, width, height, qr.toBitmap(), qr.getSize().width, rect);
    return nativeImage.createFromBitmap(canvas, { width, height }).toPNG();
  }

  private inject(actions: InputAction[]): void {
    const contents = this.view?.webContents;
    if (!contents || contents.isDestroyed()) return;
    this.injecting = true;
    try {
      for (const action of actions) {
        switch (action.kind) {
          case "mouse":
            contents.sendInputEvent({ type: action.type, x: action.x, y: action.y, button: action.button, clickCount: action.clickCount });
            break;
          case "wheel":
            contents.sendInputEvent({ type: "mouseWheel", x: action.x, y: action.y, deltaX: action.deltaX, deltaY: action.deltaY, canScroll: true });
            break;
          case "text":
            void contents.insertText(action.text);
            break;
          case "key":
            contents.sendInputEvent({ type: action.type, keyCode: action.keyCode });
            break;
          case "navigate":
            if (action.action === "back" && contents.navigationHistory.canGoBack()) contents.navigationHistory.goBack();
            else if (action.action === "forward" && contents.navigationHistory.canGoForward()) contents.navigationHistory.goForward();
            else if (action.action === "reload") contents.reload();
            break;
        }
      }
    } finally {
      this.injecting = false;
    }
  }

  private authorized(request: IncomingMessage): boolean {
    const supplied = request.headers.authorization?.replace(/^Bearer\s+/i, "") ?? "";
    const expected = Buffer.from(this.token);
    const actual = Buffer.from(supplied);
    return actual.length === expected.length && timingSafeEqual(actual, expected);
  }

  private async handle(request: IncomingMessage, response: ServerResponse): Promise<void> {
    if (!this.authorized(request)) return this.problem(response, 401, "renderer authentication required");
    const url = new URL(request.url ?? "/", "http://renderer.invalid");
    if (request.method === "GET" && url.pathname === "/v1/output") {
      return this.json(response, 200, { standby: this.delegate.standby() });
    }
    if (request.method === "GET" && url.pathname === "/v1/display") {
      return this.json(response, 200, this.displayMetrics());
    }
    if (request.method === "POST" && url.pathname === "/v1/screen-preferences") {
      const body = await this.readJSON(request, response);
      if (!body) return;
      if (typeof body.galleryMode !== "boolean" || typeof body.uiScale !== "string" || !["auto", "compact", "normal", "large", "extra-large"].includes(body.uiScale)) {
        return this.problem(response, 400, "invalid screen preferences");
      }
      this.preferences = { galleryMode: body.galleryMode, uiScale: body.uiScale };
      this.publishScreenContext();
      response.writeHead(204).end();
      return;
    }
    if (request.method === "POST" && url.pathname === "/v1/assignment") {
      const body = await this.readJSON(request, response);
      if (!body) return;
      const changedAt = typeof body.changedAt === "string" ? Date.parse(body.changedAt) : Number.NaN;
      if (typeof body.generation !== "string" || body.generation.length === 0 || body.generation.length > 128) return this.problem(response, 400, "assignment generation must be a non-empty string");
      if (body.releaseDigest !== null && typeof body.releaseDigest !== "string") return this.problem(response, 400, "assignment releaseDigest must be a string or null");
      if (!Number.isFinite(changedAt)) return this.problem(response, 400, "assignment changedAt must be an RFC 3339 timestamp");
      const assignment = `${body.generation}:${body.releaseDigest}`;
      if (assignment !== this.assignment) {
        this.cancelPendingApp();
        if (this.assets) this.closeWindows();
        this.assignment = assignment;
        this.waitingForLaunch = supportsAppAssets && body.releaseDigest !== null;
      }
      this.delegate.assignmentChanged(changedAt);
      response.writeHead(204).end();
      return;
    }
    if (request.method === "POST" && url.pathname === "/v1/software-update") {
      const body = await this.readJSON(request, response);
      if (!body) return;
      if (typeof body.version !== "string" || !isVersion(body.version)) return this.problem(response, 400, "software update version must be semantic");
      if (typeof body.feedDir !== "string" || !path.isAbsolute(body.feedDir)) return this.problem(response, 400, "software update feedDir must be an absolute path");
      const rejected = this.delegate.softwareUpdate(body.version, body.feedDir);
      if (rejected) return this.problem(response, 400, rejected);
      return this.json(response, 202, { accepted: true });
    }
    if (request.method === "POST" && url.pathname === "/v1/windows") {
      const body = await this.readJSON(request, response);
      if (!body) return;
      const kind = body.kind ?? "bridge";
      // Absent for ordinary assignments, false for the initial playlist item,
      // true for boundaries driven by the still-running fallback schedule.
      const transition = body.scheduleTransition;
      if (transition !== undefined) {
        if (typeof transition !== "boolean" || kind === "composition" || body.appAssets !== undefined) {
          return this.problem(response, 400, "invalid schedule transition");
        }
        if (transition && this.output?.appContext) return this.problem(response, 409, "renderer output was replaced");
      }
      if (kind === "composition") return this.createComposition(randomUUID(), body, response);
      if (kind !== "bridge" && kind !== "web") return this.problem(response, 400, "renderer kind must be bridge, web, or composition");
      let target: URL | undefined;
      if (kind === "web") {
        target = typeof body.url === "string" ? webURL(body.url) : undefined;
        if (!target) return this.problem(response, 400, "web target must be an absolute HTTP(S) URL without credentials");
      } else {
        target = typeof body.url === "string" ? this.loopbackURL(body.url) : undefined;
        if (!target) return this.problem(response, 400, "renderer target must be a loopback HTTP URL");
      }
      let remoteURL: string | undefined;
      if (body.remote !== undefined) {
        const remote = parseRemoteBody(body.remote);
        if (typeof remote === "string") return this.problem(response, 400, remote);
        remoteURL = remote.qrURL;
      }
      const id = randomUUID();
      const appContext = transition === undefined && kind === "web" && target.searchParams.has("cuelightScreenContext");
      const endpoint = assetEndpoint(body.appAssets);
      if (supportsAppAssets && body.appAssets !== undefined && (!endpoint || !appContext || !new URLSearchParams(target.hash.slice(1)).get("cuelight-token"))) {
        return this.problem(response, 400, "invalid app asset launch");
      }
      // Advancing the fallback must not restart a slow app load. The app
      // can win during either await below; never reclaim it on completion.
      if (!transition) this.cancelPendingApp();
      const output: ManagedOutput = { id, kind, origin: target.origin, appContext };
      if (appContext) return this.stageApp(output, target, endpoint, remoteURL, response);
      this.endHandover();
      this.output = output;
      this.cursor.x = 0;
      this.cursor.y = 0;
      this.glow.hide();
      try {
        const view = this.ensureView(kind);
        if (remoteURL) output.qr = await this.loadOverlay(remoteURL);
        else this.overlay?.setVisible(false);
        if (this.output !== output) return this.problem(response, 409, "renderer output was replaced");
        await view.webContents.loadURL(target.toString());
        if (this.output !== output) return this.problem(response, 409, "renderer output was replaced");
      } catch (error) {
        if (this.output !== output) return this.problem(response, 409, "renderer output was replaced");
        this.output = undefined;
        this.outputSeq = undefined;
        this.delegate.outputChanged();
        return this.problem(response, 502, error instanceof Error ? error.message : "renderer load failed");
      }
      // Arbitrate only once the page is loaded, so a winning switch is never blank.
      this.waitingForLaunch = false;
      this.closeStage();
      this.outputSeq = nextSequence();
      this.setOnAir(this.onAir);
      this.delegate.outputChanged();
      return this.json(response, 201, { id });
    }
    const screenshotMatch = url.pathname.match(/^\/v1\/windows\/([^/]+)\/screenshot$/);
    const screenshotWindowID = screenshotMatch?.[1];
    if (screenshotWindowID && request.method === "GET") {
      const stage = this.stage;
      if (this.output?.id !== decodeURIComponent(screenshotWindowID) || (!stage && (!this.view || this.view.webContents.isDestroyed()))) {
        return this.problem(response, 404, "renderer window not found");
      }
      try {
        const png = await this.captureOutput();
        if (png.length === 0) return this.problem(response, 502, "renderer produced an empty screenshot");
        if (png.length > 16 * 1024 * 1024) return this.problem(response, 413, "renderer screenshot is too large");
        response.writeHead(200, {
          "Content-Type": "image/png",
          "Content-Length": String(png.length),
          "Cache-Control": "no-store",
        });
        response.end(png);
        return;
      } catch (error) {
        return this.problem(response, 502, error instanceof Error ? error.message : "renderer screenshot failed");
      }
    }
    const placementsMatch = url.pathname.match(/^\/v1\/windows\/([^/]+)\/placements$/);
    const placementsWindowID = placementsMatch?.[1];
    if (placementsWindowID && request.method === "POST") {
      const stage = this.stage;
      if (this.output?.id !== decodeURIComponent(placementsWindowID) || !stage) return this.problem(response, 404, "composition window not found");
      const body = await this.readJSON(request, response);
      if (!body) return;
      const placements = parsePlacements(body.placements, stage.spec);
      if (typeof placements === "string") return this.problem(response, 400, placements);
      try {
        await stage.setPlacements(placements);
        if (this.overlay && this.output?.qr) this.host?.contentView.addChildView(this.overlay);
      } catch (error) {
        return this.problem(response, 502, error instanceof Error ? error.message : "placement update failed");
      }
      response.writeHead(204).end();
      return;
    }
    const inputMatch = url.pathname.match(/^\/v1\/windows\/([^/]+)\/input$/);
    const inputWindowID = inputMatch?.[1];
    if (inputWindowID && request.method === "POST") {
      if (this.output?.id !== decodeURIComponent(inputWindowID) || !this.view || this.view.webContents.isDestroyed()) {
        return this.problem(response, 404, "renderer window not found");
      }
      const body = await this.readJSON(request, response);
      if (!body) return;
      const events = parseInputBody(body);
      if (typeof events === "string") return this.problem(response, 400, events);
      const { width, height } = this.view.getBounds();
      const web = this.output.kind === "web";
      // Bridge outputs handle remote keys themselves; only web outputs accept navigation shortcuts.
      const actions = events.flatMap((event) => mapRemoteEvent(event, { width, height }, this.cursor)).filter((action) => web || action.kind !== "navigate");
      this.inject(actions);
      // Injected input does not move the OS cursor, so draw where it lands.
      if (web && this.onAir && actions.some((action) => action.kind === "mouse" || action.kind === "wheel")) this.glow.show(this.cursor);
      response.writeHead(204).end();
      return;
    }
    const remoteMatch = url.pathname.match(/^\/v1\/windows\/([^/]+)\/remote$/);
    const remoteWindowID = remoteMatch?.[1];
    if (remoteWindowID && request.method === "POST") {
      if (this.output?.id !== decodeURIComponent(remoteWindowID)) return this.problem(response, 404, "renderer window not found");
      const body = await this.readJSON(request, response);
      if (!body) return;
      const remote = parseRemoteBody(body);
      if (typeof remote === "string") return this.problem(response, 400, remote);
      const output = this.output;
      try {
        output.qr = remote.qrURL ? await this.loadOverlay(remote.qrURL) : undefined;
      } catch (error) {
        return this.problem(response, 502, error instanceof Error ? error.message : "renderer remote update failed");
      }
      // The window may have been replaced while the overlay loaded.
      if (this.output === output && this.overlay) {
        if (output.qr && this.stage) this.host?.contentView.addChildView(this.overlay);
        this.overlay.setVisible(this.onAir && Boolean(output.qr));
        this.publishScreenContext();
      }
      response.writeHead(204).end();
      return;
    }
    const match = url.pathname.match(/^\/v1\/windows\/([^/]+)$/);
    const windowID = match?.[1];
    if (windowID && request.method === "GET") {
      const contents = this.view?.webContents;
      const active = this.output?.id === decodeURIComponent(windowID) && !this.output.silent && (this.stage ? this.stage.alive()
        : contents && !contents.isDestroyed() && !contents.isCrashed() && (!this.assets || this.assets.active()));
      return active ? this.json(response, 200, { alive: true }) : this.problem(response, 404, "renderer window not found");
    }
    if (windowID && request.method === "DELETE") {
      if (this.output?.id !== decodeURIComponent(windowID)) return this.problem(response, 404, "renderer window not found");
      // The window is gone for the player at once; its frame stays up briefly for a replacement.
      if (this.assets) {
        this.assets.close();
        this.waitingForLaunch = true;
      }
      this.output = undefined;
      this.endHandover();
      this.handover = setTimeout(() => {
        this.handover = undefined;
        if (this.output) return;
        // No replacement came: stop the composition's timers and media.
        if (this.assets) this.destroyView();
        this.closeStage();
        this.outputSeq = undefined;
        this.delegate.outputChanged();
      }, handoverMs);
      response.writeHead(204).end();
      return;
    }
    this.problem(response, 404, "renderer route not found");
  }

  private loopbackURL(value: string): URL | undefined {
    try {
      const parsed = new URL(value);
      if (parsed.protocol !== "http:" || parsed.username || parsed.password) return undefined;
      const host = parsed.hostname.replace(/^\[|\]$/g, "");
      if (isIP(host) === 0 || (host !== "127.0.0.1" && host !== "::1")) return undefined;
      return parsed;
    } catch {
      return undefined;
    }
  }

  private async readJSON(request: IncomingMessage, response: ServerResponse): Promise<Record<string, unknown> | undefined> {
    const chunks: Buffer[] = [];
    let size = 0;
    for await (const chunk of request) {
      const value = Buffer.isBuffer(chunk) ? chunk : Buffer.from(chunk);
      size += value.length;
      if (size > 1024 * 1024) {
        this.problem(response, 413, "renderer request is too large");
        return undefined;
      }
      chunks.push(value);
    }
    try {
      const value: unknown = JSON.parse(Buffer.concat(chunks).toString("utf8"));
      if (value && typeof value === "object" && !Array.isArray(value)) return value as Record<string, unknown>;
      this.problem(response, 400, "renderer request must be a JSON object");
      return undefined;
    } catch {
      this.problem(response, 400, "renderer request is invalid JSON");
      return undefined;
    }
  }

  private json(response: ServerResponse, status: number, body: unknown): void {
    response.writeHead(status, { "Content-Type": "application/json", "Cache-Control": "no-store" });
    response.end(JSON.stringify(body));
  }

  private problem(response: ServerResponse, status: number, detail: string): void {
    this.json(response, status, { status, detail });
  }
}
