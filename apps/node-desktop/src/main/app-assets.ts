import { protocol, session, webFrameMain, type WebContents, type WebFrameMain } from "electron";
import { randomBytes } from "node:crypto";
import path from "node:path";
import { webURL } from "./remote-input";

const scheme = "cuelight-asset";
const prefix = `${scheme}://local/`;
const frameHeader = "X-Cuelight-Document";
const lifetimeMs = 5 * 60_000;
const mediaType = /^(?:video\/(?:mp4|webm)|audio\/(?:mpeg|mp4|ogg|webm|wav|aac|flac)|image\/(?:jpeg|png|webp|gif|avif))$/;
const mediaID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/;

export const supportsAppAssets = process.platform === "linux" || process.platform === "darwin";

export function registerAssetScheme(): void {
  if (supportsAppAssets) protocol.registerSchemesAsPrivileged([{
    scheme, privileges: { standard: true, secure: true, stream: true, supportFetchAPI: true, corsEnabled: true },
  }]);
}

export interface AssetEndpoint { baseUrl: string; token: string; join: boolean; managed?: boolean }

/** Supplied only over the authenticated renderer endpoint, never by the page. */
export function assetEndpoint(value: unknown): AssetEndpoint | undefined {
  if (!supportsAppAssets || !value || typeof value !== "object") return;
  const { baseUrl, token, join, managed } = value as Record<string, unknown>;
  if (typeof baseUrl !== "string" || !/^http:\/\/127\.0\.0\.1:[1-9]\d{0,4}\/app-assets$/.test(baseUrl) || !URL.canParse(baseUrl)) return;
  if (typeof token !== "string" || !/^[A-Za-z0-9_-]{43}$/.test(token)) return;
  return { baseUrl, token, join: join === true, ...(managed === true && join === true && { managed: true }) };
}

/** Never open a privileged launch in the ordinary persistent web partition. */
export async function assetPreferences(partition: string): Promise<Electron.WebPreferences> {
  const isolated = session.fromPartition(partition, { cache: false });
  await isolated.clearStorageData();
  return { session: isolated, v8CacheOptions: "none", preload: path.join(__dirname, "../preload/app-assets.js") };
}

function opaque(): string { return randomBytes(32).toString("base64url"); }

/** One launch, one document. No ambient access in other views, workers or frames. */
export class AppAssetDocument {
  private readonly controller = new AbortController();
  private readonly stamp = opaque();
  private readonly urls = new Map<string, { path: string; sha256: string; expires: number; playback: boolean }>();
  private frame?: WebFrameMain;
  private readonly origin: string;

  constructor(private readonly contents: WebContents, target: URL, private readonly endpoint: AssetEndpoint) {
    this.origin = target.origin;
    const isolated = contents.session;
    // protocol.handle has no initiator. Only Electron's frame-aware request hook
    // can stamp a request, and only this partition knows how to serve the scheme.
    isolated.webRequest.onBeforeSendHeaders({ urls: [`${prefix}*`] }, (request, done) => {
      if (!this.owns(request.frame) || !["image", "media", "xhr"].includes(request.resourceType)) return done({ cancel: true });
      done({ requestHeaders: { ...request.requestHeaders, [frameHeader]: this.stamp } });
    });
    // Without a sandbox a same-origin iframe can use parent.cuelightAssets
    // directly. Append to, rather than replace, any site-provided CSP.
    isolated.webRequest.onHeadersReceived({ urls: ["<all_urls>"], types: ["subFrame"] }, (request, done) => {
      if (webURL(request.url)?.origin !== this.origin) return done({});
      const headers = request.responseHeaders ?? {};
      const key = Object.keys(headers).find(name => name.toLowerCase() === "content-security-policy") ?? "Content-Security-Policy";
      headers[key] = [...(headers[key] ?? []), "sandbox allow-scripts allow-forms allow-pointer-lock"];
      done({ responseHeaders: headers });
    });
    isolated.protocol.handle(scheme, (request) => this.serve(request));
    this.controller.signal.addEventListener("abort", () => {
      this.urls.clear();
      isolated.webRequest.onBeforeSendHeaders(null);
      isolated.webRequest.onHeadersReceived(null);
      isolated.protocol.unhandle(scheme);
    }, { once: true });

    // The first commit must be the exact native launch, not a redirect, HTTP
    // error page or subsequent reload. replaceState may strip the app grant.
    contents.on("will-redirect", (event) => { if (event.isMainFrame) event.preventDefault(); });
    contents.on("did-start-navigation", (event) => {
      if (event.isMainFrame && !event.isSameDocument && this.frame) this.close();
    });
    contents.on("did-frame-navigate", (_event, url, status, _text, main, processId, routingId) => {
      if (!main) {
        if (status >= 400) this.failedFrame(url, processId, routingId);
      } else if (this.frame || url !== target.href || status < 200 || status >= 300) {
        this.close();
      } else {
        this.frame = contents.mainFrame;
      }
    });
    contents.on("did-fail-load", (_event, code, _message, url, main, processId, routingId) => {
      if (main) this.close();
      else if (code !== -3) this.failedFrame(url, processId, routingId); // ERR_ABORTED: intentionally replaced frame
    });
    contents.once("destroyed", () => this.close());
    contents.once("render-process-gone", () => this.close());
    contents.ipc.on("assets:bind", (event) => {
      event.returnValue = this.owns(event.senderFrame) ? { join: endpoint.join, managed: endpoint.managed } : null;
    });
    contents.ipc.handle("assets:resolve", (event, id, sha256, playback) => {
      if (!this.owns(event.senderFrame) || (playback && !endpoint.join)) return null;
      return this.resolve(id, sha256, playback === true);
    });
  }

  close(): void { this.controller.abort(); }

  active(): boolean { return this.owns(this.frame); }

  private owns(frame: WebFrameMain | null | undefined): boolean {
    return !this.controller.signal.aborted && !!frame && frame === this.frame && !frame.isDestroyed() && !frame.detached
      && !this.contents.isDestroyed() && frame === this.contents.mainFrame && frame.origin === this.origin;
  }

  private failedFrame(url: string, processId: number, routingId: number): void {
    if (!this.active()) return;
    // The app gives each iframe navigation its own name. A redirect can change
    // origin, and a nested frame's failure says nothing about its parent.
    const child = webFrameMain.fromId(processId, routingId);
    if (!child || child.detached || child.parent !== this.frame || !child.name) return;
    const source = webURL(url);
    if (source) this.frame!.send("assets:frame-failure", { frameName: child.name, origin: source.origin });
  }

  private async resolve(id: unknown, sha256: unknown, playback: boolean): Promise<string | null> {
    if (typeof id !== "string" || !mediaID.test(id) || typeof sha256 !== "string" || !/^[a-f0-9]{64}$/.test(sha256)) return null;
    const { baseUrl, token } = this.endpoint;
    try {
      // Playback can refresh a just-nominated manifest; resolution is local only.
      const response = await fetch(`${baseUrl}/${playback ? "play" : "resolve"}`, {
        method: "POST", redirect: "error", signal: AbortSignal.any([this.controller.signal, AbortSignal.timeout(playback ? 5000 : 3000)]),
        headers: { Authorization: `Bearer ${token}`, "Content-Type": "application/json" }, body: JSON.stringify({ id, sha256 }),
      });
      if (response.status !== 200) {
        await response.body?.cancel();
        return null;
      }
      const { path } = await response.json();
      if (!this.active() || typeof path !== "string" || !/^\/content\/[A-Za-z0-9_-]{43}$/.test(path)) return null;
      const url = prefix + opaque();
      // Managed handles live only in this document. Native checks current
      // signed authority on every read, including seeks across a loop.
      if (this.urls.size >= 256) this.urls.delete(this.urls.keys().next().value!);
      this.urls.set(url, { path, sha256, expires: this.endpoint.managed ? Infinity : performance.now() + lifetimeMs, playback });
      return url;
    } catch {
      return null; // Unavailable native cache: the app can still stream.
    }
  }

  private async serve(request: Request): Promise<Response> {
    const entry = this.urls.get(request.url);
    const miss = () => new Response(null, { status: 404, headers: { "Cache-Control": "no-store" } });
    if (!entry || !this.active() || request.headers.get(frameHeader) !== this.stamp || performance.now() >= entry.expires
      || (request.method !== "GET" && request.method !== "HEAD")) return miss();
    const { baseUrl, token } = this.endpoint;
    const range = request.headers.get("Range");
    if (range !== null && !/^bytes=(?:\d+-\d*|-\d+)$/.test(range)) return miss();
    // Bound waiting for response headers, not the duration of playback.
    const pending = new AbortController();
    const timeout = setTimeout(() => pending.abort(), 3000);
    try {
      // Only forward the byte range. The sidecar validates and pins the exact
      // revision on every request, including seeks, until the stream closes.
      const upstream = await fetch(baseUrl + entry.path, {
        method: request.method, redirect: "error", signal: AbortSignal.any([this.controller.signal, request.signal, pending.signal]),
        headers: { Authorization: `Bearer ${token}`, ...(range && { Range: range }) },
      });
      const { status } = upstream;
      const headers = new Headers({
        "Cache-Control": "no-store", "Content-Security-Policy": "sandbox; default-src 'none'", "X-Content-Type-Options": "nosniff",
        "Access-Control-Allow-Origin": this.origin, "Access-Control-Expose-Headers": "Content-Range, Accept-Ranges",
      });
      if (status === 416) {
        await upstream.body?.cancel();
        headers.set("Content-Range", upstream.headers.get("Content-Range") ?? "");
        return new Response(null, { status, headers });
      }
      const type = upstream.headers.get("Content-Type");
      // A growing object has a signed target digest but no verified ETag.
      // Never allow such bytes on a cache-only handle, even after a seek.
      const streaming = upstream.headers.get("X-Cuelight-Streaming");
      const etag = upstream.headers.get("ETag");
      const matches = streaming === null ? etag === `"${entry.sha256}"`
        : entry.playback && etag === null && streaming === entry.sha256;
      if (!this.active() || (status !== 200 && status !== 206) || !type || !mediaType.test(type) || !matches) {
        await upstream.body?.cancel();
        return miss();
      }
      headers.set("Content-Type", type);
      for (const key of ["Content-Length", "Content-Range", "Accept-Ranges"]) {
        const value = upstream.headers.get(key);
        if (value !== null) headers.set(key, value);
      }
      return new Response(upstream.body, { status, headers });
    } catch {
      return miss();
    } finally {
      clearTimeout(timeout);
    }
  }
}
