import { contextBridge, ipcRenderer } from "electron";

// Bind before app scripts start. Never pass the IPC event or native endpoint
// through the context bridge, even to the assigned application.
if (process.isMainFrame && window === window.top && ipcRenderer.sendSync("assets:bind") === true) {
  contextBridge.exposeInMainWorld("cuelightAssets", {
    async resolveAsset(id: string, sha256: string): Promise<string | null> {
      if (typeof id !== "string" || id.length !== 36 || typeof sha256 !== "string" || sha256.length !== 64) return null;
      return ipcRenderer.invoke("assets:resolve", id, sha256);
    },
    onFrameFailure(callback: (origin: string) => void): () => void {
      const listener = (_event: Electron.IpcRendererEvent, origin: string) => callback(origin);
      ipcRenderer.on("assets:frame-failure", listener);
      return () => { ipcRenderer.off("assets:frame-failure", listener); };
    },
  });
}
