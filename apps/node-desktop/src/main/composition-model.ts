// Pure composition model for the desktop renderer: request validation, canvas
// geometry, stacking, placement expiry, and screenshot compositing. Kept free
// of Electron runtime imports so it can be unit-tested.

import { isIP } from "node:net";
import { webURL } from "./remote-input";

export type ContentKind = "text" | "web" | "media";

export interface LayerContent {
  kind: ContentKind;
  text?: string;
  url?: string;
  mediaUrl?: string;
  mediaType?: string;
  fit: "fit" | "fill";
  color?: string;
  background?: string;
  fontSize?: number;
  muted: boolean;
}

export interface LayerSpec {
  id: string;
  x: number;
  y: number;
  width: number;
  height: number;
  zIndex: number;
  content?: LayerContent;
}

export interface CompositionSpec {
  id: string;
  width: number;
  height: number;
  layers: LayerSpec[];
}

export interface PlacementSpec {
  id: string;
  zoneId: string;
  content: LayerContent;
  /** Absolute local expiry in epoch milliseconds. */
  expiresAt: number;
}

export interface Rect { x: number; y: number; width: number; height: number }
export interface CanvasTransform { scale: number; offsetX: number; offsetY: number }

export const maxLayers = 16;
export const maxDimension = 7680;
const maxTextLength = 2000;
const maxURLLength = 2048;
const maxZIndex = 10000;
const mediaTypes: Record<string, true> = { "image/jpeg": true, "image/png": true, "image/webp": true, "video/mp4": true };
const layerIDPattern = /^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$/;
const hexColorPattern = /^(#[0-9A-Fa-f]{3}|#[0-9A-Fa-f]{4}|#[0-9A-Fa-f]{6}|#[0-9A-Fa-f]{8}|transparent)$/;
const rgbColorPattern = /^rgba?\(\s*(\d{1,3})\s*,\s*(\d{1,3})\s*,\s*(\d{1,3})\s*(?:,\s*(?:0|1|0?\.\d{1,4}|1\.0{1,4})\s*)?\)$/;
const mediaPathPattern = /^\/bridge\/v1\/media\/[0-9a-f]{64}$/;
// eslint-disable-next-line no-control-regex
const controlPattern = /[\u0000-\u0008\u000b-\u001f\u007f-\u009f]/;

/** Literal colors only, matching the canonical release validation. */
export function validColor(value: string): boolean {
  if (hexColorPattern.test(value)) return true;
  const match = rgbColorPattern.exec(value);
  if (!match) return false;
  if (value.startsWith("rgba(") !== ((value.match(/,/g) ?? []).length === 3)) return false;
  return match.slice(1, 4).every((channel) => Number(channel) <= 255);
}

/** Bridge media is served only by the local player on a loopback address. */
export function loopbackMediaURL(value: string): URL | undefined {
  try {
    const parsed = new URL(value);
    if (parsed.protocol !== "http:" || parsed.username || parsed.password || parsed.search || parsed.hash) return undefined;
    const host = parsed.hostname.replace(/^\[|\]$/g, "");
    if (isIP(host) === 0 || (host !== "127.0.0.1" && host !== "::1")) return undefined;
    return mediaPathPattern.test(parsed.pathname) ? parsed : undefined;
  } catch {
    return undefined;
  }
}

function finite(value: unknown): value is number {
  return typeof value === "number" && Number.isFinite(value);
}

export function parseContent(value: unknown): LayerContent | string {
  const body = value as Record<string, unknown> | null;
  if (!body || typeof body !== "object" || Array.isArray(body)) return "layer content must be an object";
  const kind = body.kind;
  if (kind !== "text" && kind !== "web" && kind !== "media") return "layer content kind must be text, web, or media";
  const fit = body.fit ?? "fit";
  if (fit !== "fit" && fit !== "fill") return "layer content fit must be fit or fill";
  const muted = body.muted ?? true;
  if (typeof muted !== "boolean") return "layer content muted must be a boolean";
  const content: LayerContent = { kind, fit, muted };
  for (const field of ["color", "background"] as const) {
    const color = body[field];
    if (color === undefined) continue;
    if (typeof color !== "string" || !validColor(color)) return `layer content ${field} must be a literal color`;
    content[field] = color;
  }
  if (body.fontSize !== undefined && body.fontSize !== 0) {
    if (!finite(body.fontSize) || body.fontSize < 8 || body.fontSize > 512) return "layer content fontSize must be between 8 and 512";
    content.fontSize = body.fontSize;
  }
  switch (kind) {
    case "text": {
      const text = body.text;
      if (typeof text !== "string" || text.trim().length === 0 || [...text].length > maxTextLength || controlPattern.test(text)) {
        return "text content must be 1-2000 printable characters";
      }
      content.text = text;
      break;
    }
    case "web": {
      const url = typeof body.url === "string" && body.url.length <= maxURLLength ? webURL(body.url) : undefined;
      if (!url) return "web content must be an absolute HTTP(S) URL without credentials";
      content.url = url.toString();
      break;
    }
    case "media": {
      const url = typeof body.mediaUrl === "string" ? loopbackMediaURL(body.mediaUrl) : undefined;
      if (!url) return "media content must reference loopback bridge media";
      if (typeof body.mediaType !== "string" || !Object.hasOwn(mediaTypes, body.mediaType)) return "media content type is unsupported";
      content.mediaUrl = url.toString();
      content.mediaType = body.mediaType;
      break;
    }
  }
  return content;
}

export function parseComposition(value: unknown): CompositionSpec | string {
  const body = value as Record<string, unknown> | null;
  if (!body || typeof body !== "object" || Array.isArray(body)) return "composition must be an object";
  const { id, width, height, layers } = body;
  if (typeof id !== "string" || id.length === 0 || id.length > 128) return "composition id must be a nonempty identifier";
  if (!Number.isInteger(width) || !Number.isInteger(height) || (width as number) < 1 || (height as number) < 1 || (width as number) > maxDimension || (height as number) > maxDimension) {
    return `composition width and height must be integers between 1 and ${maxDimension}`;
  }
  if (!Array.isArray(layers) || layers.length < 1 || layers.length > maxLayers) return `composition must have 1-${maxLayers} layers`;
  const spec: CompositionSpec = { id, width: width as number, height: height as number, layers: [] };
  const seen = new Set<string>();
  for (const raw of layers) {
    const layer = raw as Record<string, unknown> | null;
    if (!layer || typeof layer !== "object") return "composition layer must be an object";
    if (typeof layer.id !== "string" || !layerIDPattern.test(layer.id) || seen.has(layer.id)) return "composition layer ids must be unique URL-safe identifiers";
    seen.add(layer.id);
    const { x, y, width: layerWidth, height: layerHeight, zIndex } = layer;
    if (!finite(x) || !finite(y) || !finite(layerWidth) || !finite(layerHeight) || x < 0 || y < 0 || layerWidth <= 0 || layerHeight <= 0 || x + layerWidth > spec.width || y + layerHeight > spec.height) {
      return `layer ${layer.id} must lie inside the canvas with a positive size`;
    }
    if (!Number.isInteger(zIndex) || Math.abs(zIndex as number) > maxZIndex) return `layer ${layer.id} zIndex is invalid`;
    const parsed: LayerSpec = { id: layer.id, x, y, width: layerWidth, height: layerHeight, zIndex: zIndex as number };
    if (layer.content !== undefined && layer.content !== null) {
      const content = parseContent(layer.content);
      if (typeof content === "string") return `layer ${layer.id}: ${content}`;
      parsed.content = content;
    }
    spec.layers.push(parsed);
  }
  return spec;
}

/** Parses a complete placement set; at most one placement per known zone. */
export function parsePlacements(value: unknown, spec: CompositionSpec): PlacementSpec[] | string {
  if (!Array.isArray(value) || value.length > maxLayers) return `placements must be an array of at most ${maxLayers}`;
  const zones = new Set(spec.layers.map((layer) => layer.id));
  const used = new Set<string>();
  const placements: PlacementSpec[] = [];
  for (const raw of value) {
    const body = raw as Record<string, unknown> | null;
    if (!body || typeof body !== "object") return "placement must be an object";
    if (typeof body.id !== "string" || body.id.length === 0 || body.id.length > 128) return "placement id is required";
    if (typeof body.zoneId !== "string" || !zones.has(body.zoneId)) return "placement zone is not in the composition";
    if (used.has(body.zoneId)) return "a zone may have only one placement";
    used.add(body.zoneId);
    const expiresAt = typeof body.expiresAt === "string" ? Date.parse(body.expiresAt) : Number.NaN;
    if (!Number.isFinite(expiresAt)) return "placement expiresAt must be an RFC 3339 timestamp";
    const content = parseContent(body.content);
    if (typeof content === "string") return `placement ${body.id}: ${content}`;
    placements.push({ id: body.id, zoneId: body.zoneId, content, expiresAt });
  }
  return placements;
}

/** Uniform scale with letterboxing so the whole logical canvas fits the output. */
export function canvasTransform(canvas: { width: number; height: number }, output: { width: number; height: number }): CanvasTransform {
  const scale = Math.max(0, Math.min(output.width / canvas.width, output.height / canvas.height));
  return { scale, offsetX: (output.width - canvas.width * scale) / 2, offsetY: (output.height - canvas.height * scale) / 2 };
}

/** Integer view bounds for a logical rectangle; edges are rounded so adjacent zones share them. */
export function layerRect(layer: Rect, transform: CanvasTransform): Rect {
  const left = Math.round(transform.offsetX + layer.x * transform.scale);
  const top = Math.round(transform.offsetY + layer.y * transform.scale);
  const right = Math.round(transform.offsetX + (layer.x + layer.width) * transform.scale);
  const bottom = Math.round(transform.offsetY + (layer.y + layer.height) * transform.scale);
  return { x: left, y: top, width: Math.max(0, right - left), height: Math.max(0, bottom - top) };
}

/** Bottom-to-top order: zIndex, then declaration order. */
export function stackOrder<T extends { zIndex: number }>(layers: readonly T[]): T[] {
  return layers.map((layer, index) => ({ layer, index })).sort((a, b) => a.layer.zIndex - b.layer.zIndex || a.index - b.index).map(({ layer }) => layer);
}

export function sameContent(a: LayerContent | undefined, b: LayerContent | undefined): boolean {
  return JSON.stringify(a ?? null) === JSON.stringify(b ?? null);
}

/** Placements still live at `now`, by zone. Expired ones reveal the default. */
export function livePlacements(placements: readonly PlacementSpec[], now: number): Map<string, PlacementSpec> {
  return new Map(placements.filter((placement) => placement.expiresAt > now).map((placement) => [placement.zoneId, placement]));
}

/** setTimeout cannot wait longer than this; longer expiries re-arm. */
export const maxTimerDelay = 2_147_483_647;

/**
 * Source-over blends premultiplied 4-byte pixels (alpha last) of `source`
 * (sourceWidth × rect.height) into `target` at `rect`, clipped to the target.
 */
export function blendInto(target: Buffer, targetWidth: number, targetHeight: number, source: Buffer, sourceWidth: number, rect: Rect): void {
  const startX = Math.max(0, rect.x);
  const startY = Math.max(0, rect.y);
  const endX = Math.min(targetWidth, rect.x + rect.width, rect.x + sourceWidth);
  const endY = Math.min(targetHeight, rect.y + rect.height);
  for (let y = startY; y < endY; y++) {
    for (let x = startX; x < endX; x++) {
      const s = ((y - rect.y) * sourceWidth + (x - rect.x)) * 4;
      if (s + 3 >= source.length) continue;
      const t = (y * targetWidth + x) * 4;
      const alpha = source[s + 3] ?? 0;
      if (alpha === 255) {
        source.copy(target, t, s, s + 4);
        continue;
      }
      if (alpha === 0) continue;
      const keep = 255 - alpha;
      for (let channel = 0; channel < 4; channel++) {
        target[t + channel] = Math.min(255, (source[s + channel] ?? 0) + Math.round(((target[t + channel] ?? 0) * keep) / 255));
      }
    }
  }
}

/** Trusted surface page for text and media layers: content is applied as data, never markup. */
export const surfaceDocument = `<!doctype html><html><head><meta charset="utf-8"><meta http-equiv="Content-Security-Policy" content="default-src 'none'; img-src http://127.0.0.1:* http://[::1]:*; media-src http://127.0.0.1:* http://[::1]:*; style-src 'unsafe-inline'; script-src 'unsafe-inline'"><style>html,body{margin:0;width:100%;height:100%;overflow:hidden;background:transparent;user-select:none;cursor:none}#root{position:absolute;inset:0;overflow:hidden}.text{box-sizing:border-box;width:100%;height:100%;padding:.4em .6em;display:flex;align-items:center;justify-content:center;text-align:center;white-space:pre-wrap;overflow-wrap:anywhere;word-break:break-word;overflow:hidden;font-family:system-ui,-apple-system,"Segoe UI",sans-serif;line-height:1.25}.media{display:block;width:100%;height:100%}</style></head><body><div id="root"></div><script>
window.__cuelightRender=function(c){const root=document.getElementById("root");for(const old of root.querySelectorAll("video")){old.pause();old.removeAttribute("src");old.load();}root.replaceChildren();if(!c)return;
if(c.kind==="text"){const d=document.createElement("div");d.className="text";d.textContent=c.text;d.style.color=c.color||"#ffffff";d.style.background=c.background||"rgba(0,0,0,0.6)";d.style.fontSize=(c.fontSize||48)+"px";root.appendChild(d);return;}
const video=c.mediaType==="video/mp4";const m=document.createElement(video?"video":"img");m.className="media";m.style.objectFit=c.fit==="fill"?"cover":"contain";m.style.background=c.background||"transparent";
if(video){m.autoplay=true;m.loop=true;m.playsInline=true;m.muted=c.muted;m.defaultMuted=c.muted;}m.src=c.mediaUrl;root.appendChild(m);if(video)m.play().catch(()=>{});};
</script></body></html>`;

export const surfaceURL = `data:text/html;charset=utf-8,${encodeURIComponent(surfaceDocument)}`;

/** Script applying content to a surface page; JSON is a safe JS literal. */
export function surfaceScript(content: LayerContent | undefined): string {
  return `window.__cuelightRender(${JSON.stringify(content ?? null)});`;
}
