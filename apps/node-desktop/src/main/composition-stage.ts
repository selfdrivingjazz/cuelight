import { type BrowserWindow, nativeImage, WebContentsView } from "electron";
import { createHash } from "node:crypto";
import {
  blendInto, canvasTransform, layerRect, livePlacements, maxTimerDelay, sameContent, stackOrder, surfaceScript, surfaceURL,
  type CompositionSpec, type LayerContent, type LayerSpec, type PlacementSpec,
} from "./composition-model";
import { webURL } from "./remote-input";
import type { NetworkTunnel } from "./tunnel";

type ViewRole = "web" | "surface";

interface LayerSlot {
  spec: LayerSpec;
  /** Default content. Web bases stay loaded for the life of the stage. */
  base?: WebContentsView;
  placement?: PlacementSpec;
  placementWeb?: WebContentsView;
  placementWebURL?: string;
  placementSurface?: WebContentsView;
  timer?: NodeJS.Timeout;
}

/** What the stage needs from its renderer endpoint. */
export interface StageHost {
  webPartition: string;
  tunnel?: NetworkTunnel;
  /** Physical Escape on any layer. */
  returnToControls(): void;
}

/**
 * A composition output: one persistent top-level view per layer default and
 * per-zone placement views stacked by zIndex inside the output window.
 * Placements never reload or remount a layer's default view; they cover it
 * (hidden and muted, still loaded) until replaced, cleared, or expired.
 */
export class CompositionStage {
  private readonly slots: LayerSlot[];
  private host?: BrowserWindow;
  private onAir = false;
  private closed = false;
  private scale = 1;
  /** Surface pages load once; later content is applied in place. */
  private readonly surfaceLoads = new WeakMap<WebContentsView, Promise<void>>();

  constructor(readonly spec: CompositionSpec, private readonly delegate: StageHost) {
    this.slots = stackOrder(spec.layers).map((layer) => ({ spec: layer }));
  }

  /** Creates every layer default. Failed pages reject startup rather than becoming last-known-good. */
  async load(): Promise<void> {
    const loads: Promise<void>[] = [];
    for (const slot of this.slots) {
      const content = slot.spec.content;
      if (!content) continue;
      if (content.kind === "web") {
        if (this.delegate.tunnel) await this.delegate.tunnel.prepare(this.partition("web", slot.spec.id, false));
        if (this.closed) return;
        slot.base = this.createView("web", slot.spec.id, false);
        loads.push(slot.base.webContents.loadURL(content.url!));
      } else {
        slot.base = this.createView("surface", slot.spec.id, false);
        loads.push(this.render(slot.base, content));
      }
    }
    this.restack();
    this.applyVisibility();
    await Promise.all(loads);
  }

  alive(): boolean {
    return !this.closed && this.slots.every((slot) => !slot.base || !slot.base.webContents.isDestroyed());
  }

  attach(window: BrowserWindow): void {
    if (this.host === window && !window.isDestroyed()) return;
    this.detach();
    this.host = window;
    this.restack();
    this.layout();
  }

  detach(): void {
    if (this.host && !this.host.isDestroyed()) for (const view of this.views()) this.host.contentView.removeChildView(view);
    this.host = undefined;
  }

  layout(): void {
    if (!this.host || this.host.isDestroyed()) return;
    const transform = canvasTransform(this.spec, this.host.getContentBounds());
    this.scale = transform.scale;
    for (const slot of this.slots) {
      const rect = layerRect(slot.spec, transform);
      for (const view of [slot.base, slot.placementWeb, slot.placementSurface]) {
        if (!view || view.webContents.isDestroyed()) continue;
        view.setBounds(rect);
        this.zoom(view);
      }
    }
  }

  setOnAir(onAir: boolean): void {
    this.onAir = onAir;
    this.applyVisibility();
  }

  /** Keeps keyboard focus on the bottom-most default layer; zones are decorative. */
  focus(): void {
    const target = this.focusTarget();
    if (this.onAir && target) target.webContents.focus();
  }

  /** Replaces the complete placement set. Unchanged placements keep playing untouched. */
  async setPlacements(placements: PlacementSpec[]): Promise<void> {
    const live = livePlacements(placements, Date.now());
    if (this.delegate.tunnel) {
      for (const slot of this.slots) {
        if (live.get(slot.spec.id)?.content.kind === "web" && !slot.placementWeb) {
          await this.delegate.tunnel.prepare(this.partition("web", slot.spec.id, true));
          if (this.closed) return;
        }
      }
    }
    const loads: Promise<void>[] = [];
    let created = false;
    for (const slot of this.slots) {
      const next = live.get(slot.spec.id);
      if (slot.placement && next && slot.placement.id === next.id && sameContent(slot.placement.content, next.content)) {
        slot.placement = next;
        this.schedule(slot);
        continue;
      }
      const result = this.show(slot, next);
      created ||= result.created;
      if (result.load) loads.push(result.load);
    }
    if (created) this.restack();
    this.applyVisibility();
    await Promise.all(loads);
  }

  /** Composes every visible layer into one PNG of the output's size. */
  async capture(overlay?: WebContentsView): Promise<Buffer> {
    if (!this.host || this.host.isDestroyed()) throw new Error("composition output is not attached");
    const { width, height } = this.host.getContentBounds();
    if (width <= 0 || height <= 0) throw new Error("composition output has no size");
    const canvas = Buffer.alloc(width * height * 4);
    for (let index = 3; index < canvas.length; index += 4) canvas[index] = 255;
    const views = this.shownViews();
    if (overlay) views.push(overlay);
    for (const view of views) {
      const rect = view.getBounds();
      if (rect.width <= 0 || rect.height <= 0) continue;
      const image = await view.webContents.capturePage();
      if (image.isEmpty()) continue;
      const scaled = image.resize({ width: rect.width, height: rect.height });
      blendInto(canvas, width, height, scaled.toBitmap(), scaled.getSize().width, rect);
    }
    return nativeImage.createFromBitmap(canvas, { width, height }).toPNG();
  }

  close(): void {
    if (this.closed) return;
    this.closed = true;
    for (const slot of this.slots) {
      clearTimeout(slot.timer);
      slot.timer = undefined;
      slot.placement = undefined;
    }
    const views = this.views();
    this.detach();
    for (const view of views) if (!view.webContents.isDestroyed()) view.webContents.close();
    for (const slot of this.slots) {
      slot.base = undefined;
      slot.placementWeb = undefined;
      slot.placementSurface = undefined;
    }
  }

  private show(slot: LayerSlot, placement: PlacementSpec | undefined): { created: boolean; load?: Promise<void> } {
    clearTimeout(slot.timer);
    slot.timer = undefined;
    slot.placement = placement;
    let created = false;
    let load: Promise<void> | undefined;
    const content = placement?.content;
    if (content?.kind === "web") {
      if (!slot.placementWeb || slot.placementWeb.webContents.isDestroyed()) {
        slot.placementWeb = this.createView("web", slot.spec.id, true);
        created = true;
      }
      if (slot.placementWebURL !== content.url) {
        slot.placementWebURL = content.url;
        // Accept state immediately: a page with a never-ending load must not
        // block the feed from delivering a later replacement or clear.
        void slot.placementWeb.webContents.loadURL(content.url!).catch((error: unknown) => console.error(`composition zone ${slot.spec.id} load failed:`, error));
      }
    } else if (slot.placementWeb && slot.placementWebURL !== undefined) {
      // Unload so a replaced page stops running and playing audio.
      slot.placementWebURL = undefined;
      void slot.placementWeb.webContents.loadURL("about:blank").catch(() => undefined);
    }
    if (content && content.kind !== "web") {
      if (!slot.placementSurface || slot.placementSurface.webContents.isDestroyed()) {
        slot.placementSurface = this.createView("surface", slot.spec.id, true);
        created = true;
      }
      load = this.render(slot.placementSurface, content);
    } else if (slot.placementSurface && !slot.placementSurface.webContents.isDestroyed()) {
      void this.render(slot.placementSurface, undefined);
    }
    if (placement) this.schedule(slot);
    return { created, load };
  }

  /** Local expiry: reveals the default the moment the placement's absolute expiry passes. */
  private schedule(slot: LayerSlot): void {
    clearTimeout(slot.timer);
    const placement = slot.placement;
    if (!placement) return;
    const delay = placement.expiresAt - Date.now();
    if (delay <= 0) {
      slot.timer = undefined;
      this.show(slot, undefined);
      this.applyVisibility();
      return;
    }
    slot.timer = setTimeout(() => {
      slot.timer = undefined;
      if (this.closed || slot.placement?.id !== placement.id) return;
      if (placement.expiresAt > Date.now()) return this.schedule(slot);
      this.show(slot, undefined);
      this.applyVisibility();
    }, Math.min(delay, maxTimerDelay));
  }

  private partition(role: ViewRole, zoneId: string, temporary: boolean): string {
    // Chromium zoom is shared by origin within a session. Isolate each zone
    // from ordinary pages and other zones, while retaining its logins on restart.
    const identity = createHash("sha256").update(JSON.stringify([this.spec.id, this.spec.width, this.spec.height, zoneId, role, temporary])).digest("hex");
    return `${this.delegate.webPartition}-composition-${identity}`;
  }

  private createView(role: ViewRole, zoneId: string, temporary: boolean): WebContentsView {
    const view = new WebContentsView({
      webPreferences: {
        contextIsolation: true,
        nodeIntegration: false,
        sandbox: true,
        webSecurity: true,
        partition: this.partition(role, zoneId, temporary),
      },
    });
    // Transparent like an iframe: empty areas show the layers beneath.
    view.setBackgroundColor("#00000000");
    view.setVisible(false);
    const contents = view.webContents;
    contents.setAudioMuted(true);
    // Zone URLs may be supplied by a restricted agent, not a device operator.
    // Electron otherwise grants web permissions by default.
    contents.session.setPermissionCheckHandler(() => false);
    contents.session.setPermissionRequestHandler((_contents, _permission, callback) => callback(false));
    contents.session.setDevicePermissionHandler(() => false);
    contents.setWindowOpenHandler(({ url }) => {
      if (role === "web" && webURL(url)) void contents.loadURL(url);
      return { action: "deny" };
    });
    contents.on("will-navigate", (event, destination) => {
      if (role === "surface" || !webURL(destination)) event.preventDefault();
    });
    contents.on("did-finish-load", () => this.zoom(view));
    contents.on("before-input-event", (event, input) => {
      if (input.key === "Escape") {
        event.preventDefault();
        this.delegate.returnToControls();
      }
    });
    // Zones are decorative: focus returns to the intended base layer.
    contents.on("focus", () => {
      const target = this.focusTarget();
      if (target && target !== view && !target.webContents.isDestroyed()) target.webContents.focus();
    });
    if (this.host && !this.host.isDestroyed()) {
      this.host.contentView.addChildView(view);
      this.layout();
    }
    return view;
  }

  private async render(view: WebContentsView, content: LayerContent | undefined): Promise<void> {
    const contents = view.webContents;
    if (contents.isDestroyed()) return;
    let loaded = this.surfaceLoads.get(view);
    if (!loaded) {
      loaded = contents.loadURL(surfaceURL);
      this.surfaceLoads.set(view, loaded);
    }
    await loaded;
    if (!contents.isDestroyed()) await contents.executeJavaScript(surfaceScript(content), false);
  }

  private zoom(view: WebContentsView): void {
    if (view.webContents.isDestroyed() || !(this.scale > 0)) return;
    view.webContents.setZoomFactor(Math.min(5, Math.max(0.1, this.scale)));
  }

  /** Re-adding a child moves it to the top, so adding all views in stack order restores z-order without reloading. */
  private restack(): void {
    if (!this.host || this.host.isDestroyed()) return;
    for (const view of this.views()) this.host.contentView.addChildView(view);
    this.layout();
  }

  private views(): WebContentsView[] {
    return this.slots.flatMap((slot) => [slot.base, slot.placementWeb, slot.placementSurface]).filter((view): view is WebContentsView => Boolean(view));
  }

  /** Views that are part of the picture, independent of on-air state. */
  private shownViews(): WebContentsView[] {
    return this.slots.flatMap((slot) => {
      const kind = slot.placement?.content.kind;
      const view = kind === undefined ? slot.base : kind === "web" ? slot.placementWeb : slot.placementSurface;
      return view && !view.webContents.isDestroyed() ? [view] : [];
    });
  }

  private focusTarget(): WebContentsView | undefined {
    return this.slots.find((slot) => slot.spec.content?.kind === "web" && slot.base)?.base ?? this.slots.find((slot) => slot.base)?.base;
  }

  private applyVisibility(): void {
    for (const slot of this.slots) {
      const kind = slot.placement?.content.kind;
      const placementMuted = slot.placement?.content.muted ?? true;
      this.present(slot.base, this.onAir && kind === undefined, slot.spec.content?.muted ?? true);
      this.present(slot.placementWeb, this.onAir && kind === "web", placementMuted);
      this.present(slot.placementSurface, this.onAir && kind !== undefined && kind !== "web", placementMuted);
    }
  }

  private present(view: WebContentsView | undefined, visible: boolean, muted: boolean): void {
    if (!view || view.webContents.isDestroyed()) return;
    view.setVisible(visible);
    view.webContents.setAudioMuted(!visible || muted);
  }
}
