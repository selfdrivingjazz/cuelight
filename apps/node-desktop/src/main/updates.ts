import { app } from "electron";
import { autoUpdater, type UpdateInfo } from "electron-updater";
import { createReadStream } from "node:fs";
import { stat } from "node:fs/promises";
import { createServer, type Server } from "node:http";
import path from "node:path";
import type { UpdateStatus } from "../shared/contracts";
import { compareVersions } from "../shared/version";
import { atomicJSON } from "./layout";

/** Time between a staged update and the restart that installs it, shown as a countdown. */
const installGraceMs = 10_000;

/**
 * Applies app updates handed over by a sidecar (`POST /v1/software-update`).
 * The sidecar already downloaded and verified the electron-updater feed
 * (latest*.yml + referenced files) into `feedDir`; this serves that
 * directory on loopback and lets electron-updater's generic provider install
 * it, so Electron never talks TLS to control.
 */
export class DesktopUpdater {
  private state: UpdateStatus = { appVersion: app.getVersion(), state: "idle" };
  private requested?: { version: string; resultPaths: Set<string> };
  private feed?: { server: Server; directory: string; url: string };
  private rollback?: () => void;
  private marking?: Promise<void>;
  private countdown?: NodeJS.Timeout;

  /**
   * `prepareInstall` runs right before the installer takes over (stop sidecars,
   * release the single-instance lock so the relaunched app can start) and
   * returns how to undo that if the installer fails.
   */
  constructor(private readonly onChange: () => void, private readonly prepareInstall: () => Promise<() => void>) {
    autoUpdater.autoDownload = true;
    autoUpdater.autoInstallOnAppQuit = true;
    autoUpdater.allowDowngrade = false;
    // The feed is local disk; differential (Range) downloads would only add failure modes.
    autoUpdater.disableDifferentialDownload = true;
    autoUpdater.on("checking-for-update", () => this.set({ state: "checking" }));
    autoUpdater.on("update-not-available", (info: UpdateInfo) => this.fail(`feed offers ${info.version}, nothing newer than ${app.getVersion()}`));
    autoUpdater.on("download-progress", (progress: { percent: number }) => this.set({ state: "downloading", percent: Math.round(progress.percent) }));
    autoUpdater.on("update-downloaded", (info: UpdateInfo) => {
      if (this.requested?.version === info.version) this.scheduleInstall(info.version);
      else this.fail(`downloaded version ${info.version} does not match the target`);
    });
    autoUpdater.on("error", (error: Error) => this.fail(error.message));
    autoUpdater.on("update-cancelled", () => this.fail("Update download cancelled"));
  }

  status(): UpdateStatus { return this.state; }

  /** Queues `version` from `feedDir`; returns an error message when the request is malformed. */
  request(version: string, feedDir: string): string | undefined {
    if (compareVersions(version, app.getVersion()) <= 0) return undefined;
    // Electron has one updater. Coalesce identical requests, but never attribute
    // a previous download's asynchronous error to a different version or network.
    const resultPath = path.join(path.dirname(feedDir), "result.json");
    if (this.requested) {
      if (version !== this.requested.version) return "another desktop update is in progress";
      this.requested.resultPaths.add(resultPath);
      return undefined;
    }
    this.requested = { version, resultPaths: new Set([resultPath]) };
    this.set({ state: "checking", version, percent: undefined, detail: undefined });
    void this.check(version, feedDir);
    return undefined;
  }

  /** Same atomic result format as the appliance updater. The sidecar may be
   * stopped by now, so record failures before rollback starts it again. */
  private async record(status: "installing" | "failed", error?: string): Promise<void> {
    const request = this.requested;
    if (!request) return;
    const result = { version: request.version, status, error, at: new Date().toISOString() };
    await Promise.all([...request.resultPaths].map((file) => atomicJSON(file, result)));
  }

  private fail(detail: string): void {
    if (!this.requested || this.state.state === "error") return;
    clearInterval(this.countdown);
    this.countdown = undefined;
    this.set({ state: "error", installAt: undefined, percent: undefined, detail });
    const message = detail.replace(/https?:\/\/\S+/gi, "[URL]").slice(0, 1024);
    const report = () => this.record("failed", message);
    void Promise.resolve(this.marking).then(report, report).catch((error) => console.error("Recording installer failure:", error)).finally(() => {
      const rollback = this.rollback;
      this.rollback = undefined;
      this.marking = undefined;
      this.requested = undefined;
      rollback?.();
    });
  }

  private async install(): Promise<void> {
    try {
      const rollback = await this.prepareInstall();
      if (this.state.state === "error") return rollback();
      this.rollback = rollback;
      // An external installer may exit without sending Electron an error.
      // The next sidecar checks whether the app actually changed version.
      this.marking = this.record("installing");
      await this.marking;
      if (this.status().state === "installing") autoUpdater.quitAndInstall(true, true);
    } catch (error) {
      this.fail(error instanceof Error ? error.message : String(error));
    }
  }

  /**
   * An operator targeted this version, so a staged update installs after a
   * short visible countdown whether or not something is on air; the restart
   * takes a few seconds and enabled networks start again in the new version.
   */
  private scheduleInstall(version: string): void {
    if (this.countdown) return;
    const installAt = Date.now() + installGraceMs;
    // Re-emit every second so the setup window and tray can show the countdown.
    this.countdown = setInterval(() => {
      if (Date.now() < installAt) return this.onChange();
      clearInterval(this.countdown);
      void this.install();
    }, 1_000);
    this.set({ state: "installing", version, percent: undefined, installAt, detail: undefined });
  }

  async close(): Promise<void> {
    clearInterval(this.countdown);
    const feed = this.feed;
    this.feed = undefined;
    if (!feed) return;
    // Never let a lingering updater connection hold up quitting.
    feed.server.closeAllConnections();
    await new Promise<void>((resolve) => feed.server.close(() => resolve()));
  }

  private async check(version: string, feedDir: string): Promise<void> {
    try {
      if (!(await stat(feedDir)).isDirectory()) throw new Error("feedDir is not a directory");
      const url = await this.serve(feedDir);
      if (this.requested?.version !== version) return;
      autoUpdater.setFeedURL({ provider: "generic", url });
      if (!autoUpdater.isUpdaterActive()) throw new Error("updates apply only to packaged builds");
      const update = await autoUpdater.checkForUpdates();
      if (!update) return this.fail("Desktop updater did not start");
      await update.downloadPromise;
    } catch (error) {
      if (this.requested?.version === version) this.fail(error instanceof Error ? error.message : String(error));
    }
  }

  /** Serves exactly the files directly inside `directory` on a loopback port. */
  private async serve(directory: string): Promise<string> {
    if (this.feed?.directory === directory) return this.feed.url;
    await this.close();
    const server = createServer((request, response) => {
      const name = decodeURIComponent(new URL(request.url ?? "/", "http://feed.invalid").pathname.slice(1));
      if ((request.method !== "GET" && request.method !== "HEAD") || !name || name !== path.basename(name) || name.startsWith(".")) {
        response.writeHead(404).end();
        return;
      }
      const file = path.join(directory, name);
      void stat(file).then((info) => {
        if (!info.isFile()) throw new Error("not a file");
        response.writeHead(200, { "Content-Length": String(info.size), "Cache-Control": "no-store" });
        if (request.method === "HEAD") response.end();
        else createReadStream(file).pipe(response);
      }).catch(() => response.writeHead(404).end());
    });
    await new Promise<void>((resolve, reject) => {
      server.once("error", reject);
      server.listen(0, "127.0.0.1", () => resolve());
    });
    const address = server.address();
    if (!address || typeof address === "string") throw new Error("update feed did not bind TCP");
    const url = `http://127.0.0.1:${address.port}/`;
    this.feed = { server, directory, url };
    return url;
  }

  private set(next: Partial<UpdateStatus>): void {
    this.state = { ...this.state, ...next };
    this.onChange();
  }
}
