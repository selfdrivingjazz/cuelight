import { app, type WebContents } from "electron";

// Set by the supervised single-screen launcher, never by interactive installs.
export const kiosk = process.platform === "linux" && process.env.CUELIGHT_LINUX_KIOSK === "1";

// The native reconciler rolls back and retries app launches. All other
// renderers still need the kiosk supervisor to restart the process.
const managedApps = new WeakSet<WebContents>();

export function watchAppRenderer(contents: WebContents, onCrash: () => void): void {
  managedApps.add(contents);
  contents.once("render-process-gone", (_event, details) => {
    // Let Electron finish dispatching the crash before closing the view.
    if (details.reason !== "clean-exit") setImmediate(onCrash);
  });
}

export function installKioskCrashHandler(): void {
  app.on("render-process-gone", (_event, contents, details) => {
    // Quit through before-quit so the sidecar stops before systemd relaunches us.
    if (details.reason !== "clean-exit" && !managedApps.has(contents)) app.quit();
  });
}
