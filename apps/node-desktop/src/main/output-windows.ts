import { BrowserWindow, screen } from "electron";
import type { Arbitration } from "./arbiter";
import { supportsAppAssets } from "./app-assets";
import { kiosk } from "./kiosk";
import type { RendererServer } from "./renderer-server";

// The window behind the output views has no script, credentials or network
// dependencies. It is not a player output and can never win arbitration.
const slate = `data:text/html;charset=utf-8,${encodeURIComponent(`<!doctype html>
<meta http-equiv="Content-Security-Policy" content="default-src 'none'; style-src 'unsafe-inline'">
<style>body{margin:0;background:#07131f;color:#dcedfa;display:grid;place-items:center;height:100vh;font:500 4vmin system-ui}</style>
Waiting for playback`)}`;

export interface PlacedRenderer {
  id: string;
  displayId: number;
  renderer: RendererServer;
}

interface DisplayWindow {
  window: BrowserWindow;
  /** Escape / close hid it; the next on-air change shows it again. */
  userHidden: boolean;
  shownKey?: string;
  showingSlate: boolean;
  /** Geometry last applied, so display events that don't move it are ignored. */
  placedBounds: Electron.Rectangle;
}

/** One output window per display that hosts at least one running membership. */
export class OutputWindows {
  private readonly windows = new Map<number, DisplayWindow>();
  private placed: PlacedRenderer[] = [];
  private closing = false;

  constructor(private fullScreen: boolean) {}

  /** Window for a display, created hidden on first use. */
  ensure(displayId: number): BrowserWindow {
    const existing = this.windows.get(displayId);
    if (existing && !existing.window.isDestroyed()) return existing.window;
    const bounds = this.bounds(displayId);
    const window = new BrowserWindow({
      ...bounds,
      show: false,
      backgroundColor: "#000000",
      title: "Cuelight output",
      kiosk,
      autoHideMenuBar: true,
      webPreferences: { contextIsolation: true, nodeIntegration: false, sandbox: true },
    });
    void window.loadURL(supportsAppAssets ? slate : "about:blank");
    const relayout = () => { for (const placed of this.placed) if (placed.displayId === displayId) placed.renderer.layout(); };
    window.on("resize", relayout);
    window.on("enter-full-screen", relayout);
    window.on("leave-full-screen", relayout);
    window.on("close", (event) => {
      if (this.closing) return;
      // Closing an output hides it; the window stays so standby switching is instant.
      event.preventDefault();
      if (!kiosk) this.hide(displayId);
    });
    this.windows.set(displayId, { window, userHidden: false, placedBounds: bounds, showingSlate: supportsAppAssets });
    return window;
  }

  /** Applies an arbitration: attaches views, sets on-air visibility, shows or hides windows. */
  apply(placed: PlacedRenderer[], arbitration: Arbitration): void {
    this.placed = placed;
    for (const entry of placed) {
      entry.renderer.attach(this.ensure(entry.displayId));
      entry.renderer.setOnAir(arbitration.onAir.get(entry.displayId) === entry.id && entry.renderer.hasOutput());
    }
    const used = new Set(placed.map((entry) => entry.displayId));
    for (const [displayId, state] of this.windows) {
      if (!used.has(displayId) || state.window.isDestroyed()) {
        this.destroy(displayId);
        continue;
      }
      const winner = placed.find((entry) => entry.id === arbitration.onAir.get(displayId))
        ?? placed.find((entry) => entry.displayId === displayId && entry.renderer.waitingForLaunch);
      const waiting = !!winner?.renderer.waitingForLaunch && !winner.renderer.hasOutput();
      if (waiting !== state.showingSlate) {
        // Transparent composition layers should still have a black backdrop.
        state.showingSlate = waiting;
        void state.window.loadURL(waiting ? slate : "about:blank");
      }
      const visible = winner && (winner.renderer.hasOutput() || waiting);
      const key = visible ? `${winner.id}:${winner.renderer.outputSeq ?? ""}` : undefined;
      // A different network or a new output going on air brings a hidden output back.
      if (key !== state.shownKey) state.userHidden = false;
      state.shownKey = key;
      if (visible && !state.userHidden) this.present(state, winner!.renderer);
      else this.conceal(state);
    }
  }

  setFullScreen(value: boolean): void {
    this.fullScreen = value;
    for (const [displayId, state] of this.windows) {
      if (state.window.isDestroyed()) continue;
      if (!value) this.leaveFullScreen(state.window);
      state.placedBounds = this.bounds(displayId);
      state.window.setBounds(state.placedBounds);
      if (value && state.window.isVisible()) this.enterFullScreen(state.window);
    }
  }

  /** Re-shows every output that has something on air. */
  showAll(): boolean {
    let shown = false;
    for (const [displayId, state] of this.windows) {
      if (!state.shownKey || state.window.isDestroyed()) continue;
      state.userHidden = false;
      const winner = this.placed.find((entry) => entry.displayId === displayId && `${entry.id}:${entry.renderer.outputSeq ?? ""}` === state.shownKey);
      if (winner) { this.present(state, winner.renderer); shown = true; }
    }
    return shown;
  }

  hide(displayId: number): void {
    const state = this.windows.get(displayId);
    if (!state || state.window.isDestroyed()) return;
    state.userHidden = true;
    this.conceal(state);
  }

  /**
   * Keeps windows on their displays after resolution or arrangement changes. Only acts when
   * the target geometry moved: on macOS, entering or leaving simple full screen hides or shows
   * the menu bar, which itself fires display-metrics-changed (workArea), so re-applying
   * unconditionally would toggle full screen forever and starve the main process.
   */
  relocate(): void {
    for (const [displayId, state] of this.windows) {
      if (state.window.isDestroyed()) continue;
      const next = this.bounds(displayId);
      const placed = state.placedBounds;
      if (next.x === placed.x && next.y === placed.y && next.width === placed.width && next.height === placed.height) continue;
      state.placedBounds = next;
      const fullScreen = this.isFullScreen(state.window);
      if (fullScreen) this.leaveFullScreen(state.window);
      state.window.setBounds(next);
      if (fullScreen) this.enterFullScreen(state.window);
    }
  }

  closeAll(): void {
    this.closing = true;
    for (const displayId of [...this.windows.keys()]) this.destroy(displayId);
  }

  /** Output windows, for screenshots in diagnostics. */
  all(): BrowserWindow[] { return [...this.windows.values()].map((state) => state.window).filter((window) => !window.isDestroyed()); }

  private present(state: DisplayWindow, renderer: RendererServer): void {
    const { window } = state;
    if (!window.isVisible()) {
      window.show();
      if (this.fullScreen) this.enterFullScreen(window);
    }
    window.focus();
    renderer.focus();
  }

  private conceal(state: DisplayWindow): void {
    if (state.window.isVisible()) state.window.hide();
  }

  private destroy(displayId: number): void {
    const state = this.windows.get(displayId);
    this.windows.delete(displayId);
    if (!state || state.window.isDestroyed()) return;
    // Views belong to their memberships; detach them before the window goes away.
    for (const child of state.window.contentView.children) state.window.contentView.removeChildView(child);
    state.window.destroy();
  }

  private bounds(displayId: number): Electron.Rectangle {
    const display = screen.getAllDisplays().find((candidate) => candidate.id === displayId) ?? screen.getPrimaryDisplay();
    return this.fullScreen ? display.bounds : display.workArea;
  }

  // macOS "simple" full screen avoids a separate Space, so hiding and showing is instant.
  private enterFullScreen(window: BrowserWindow): void {
    if (process.platform === "darwin") window.setSimpleFullScreen(true);
    else window.setFullScreen(true);
  }

  private leaveFullScreen(window: BrowserWindow): void {
    if (process.platform === "darwin") window.setSimpleFullScreen(false);
    else window.setFullScreen(false);
  }

  private isFullScreen(window: BrowserWindow): boolean {
    return process.platform === "darwin" ? window.isSimpleFullScreen() : window.isFullScreen();
  }
}
