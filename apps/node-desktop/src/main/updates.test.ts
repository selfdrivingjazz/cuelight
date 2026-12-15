import { mkdir, mkdtemp, readFile, rm } from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { expect, test, vi } from "vitest";
import { autoUpdater } from "electron-updater";
import { DesktopUpdater } from "./updates";

vi.mock("electron", () => ({ app: { getVersion: () => "1.0.0" } }));
vi.mock("electron-updater", async () => {
  // Vitest hoists the factory above static imports, before Electron can load.
  const { EventEmitter } = await import("node:events");
  return { autoUpdater: Object.assign(new EventEmitter(), {
    setFeedURL: vi.fn(), isUpdaterActive: () => true,
    checkForUpdates: vi.fn(async () => ({ downloadPromise: Promise.resolve([]) })),
    quitAndInstall: vi.fn(),
  }) };
});

test("after takeover, installer failure reaches only requesting sidecars before they restart", async () => {
  const root = await mkdtemp(path.join(os.tmpdir(), "update-result-"));
  const feed = (network: string) => path.join(root, network, "updates", "1.1.0");
  const result = (network: string) => readFile(path.join(root, network, "updates", "result.json"), "utf8").then(JSON.parse);
  const rollback = vi.fn();
  const updater = new DesktopUpdater(vi.fn(), async () => rollback);
  try {
    for (const network of ["one", "two", "other"]) await mkdir(feed(network), { recursive: true });
    updater.request("1.1.0", feed("one"));
    updater.request("1.1.0", feed("two"));
    expect(updater.request("1.2.0", feed("other"))).toBeTruthy();
    await vi.waitFor(() => expect(autoUpdater.checkForUpdates).toHaveBeenCalledOnce());
    vi.useFakeTimers({ toFake: ["setInterval", "clearInterval", "Date"] });
    autoUpdater.emit("update-downloaded", {
      version: "1.1.0", downloadedFile: path.join(feed("one"), "app.zip"),
      files: [], path: "app.zip", sha512: "", releaseDate: "2026-12-01T00:00:00Z",
    });
    await vi.advanceTimersByTimeAsync(10000);
    vi.useRealTimers();
    await vi.waitFor(() => expect(autoUpdater.quitAndInstall).toHaveBeenCalledOnce());
    expect(await result("one")).toMatchObject({ status: "installing", version: "1.1.0" });
    autoUpdater.emit("error", new Error("signature rejected at https://control.invalid/download?token=private"));
    await vi.waitFor(() => expect(rollback).toHaveBeenCalledOnce());
    for (const network of ["one", "two"]) {
      expect(await result(network)).toMatchObject({ status: "failed", version: "1.1.0", error: "signature rejected at [URL]" });
    }
    await expect(result("other")).rejects.toMatchObject({ code: "ENOENT" });
  } finally {
    vi.useRealTimers();
    await updater.close();
    autoUpdater.removeAllListeners();
    await rm(root, { recursive: true, force: true });
  }
});
