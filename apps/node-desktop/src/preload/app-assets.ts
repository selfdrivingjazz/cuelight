import { contextBridge, ipcRenderer } from "electron";

interface FrameFailure { frameName: string; origin: string }

function lookup(playback: boolean) {
  return async (id: string, sha256: string): Promise<string | null> => {
    if (typeof id !== "string" || id.length !== 36 || typeof sha256 !== "string" || sha256.length !== 64) return null;
    return ipcRenderer.invoke("assets:resolve", id, sha256, playback);
  };
}

// Bind before app scripts start. Never pass the IPC event or native endpoint
// through the context bridge, even to the assigned application.
const capabilities = process.isMainFrame && window === window.top && ipcRenderer.sendSync("assets:bind");
if (capabilities) {
  contextBridge.exposeInMainWorld("cuelightAssets", {
    resolveAsset: lookup(false),
    ...(capabilities.join && { joinAsset: lookup(true) }),
    ...(capabilities.managed && { managed: true }),
    onFrameFailure(callback: (failure: FrameFailure) => void): () => void {
      const listener = (_event: Electron.IpcRendererEvent, failure: FrameFailure) => callback(failure);
      ipcRenderer.on("assets:frame-failure", listener);
      return () => { ipcRenderer.off("assets:frame-failure", listener); };
    },
  });
}
