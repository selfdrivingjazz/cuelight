import type { CompositionContent, CompositionContentKind, CompositionPresentation, PlaybackPayload, PresentationKind, ReleaseEnvelope } from "./types";

export type MediaItem = PlaybackPayload & {
  id: string;
  url: string;
  mediaType: string;
  element: "image" | "video";
  startsAt?: number;
  endsAt?: number;
};

/** A live web page shown in a frame for its scheduled duration. */
export type WebItem = { id: string; webUrl: string; startsAt: number; endsAt: number };

export type ScheduleItem = MediaItem | WebItem;

/** Composition content resolved for rendering; text is shown as plain text, never markup. */
export type ContentView =
  | { kind: "text"; text: string; color: string; background: string; fontSize: number }
  | { kind: "web"; url: string; background: string }
  | { kind: "media"; id: string; url: string; mediaType: string; element: "image" | "video"; fit: "fit" | "fill"; muted: boolean; background: string };

/**
 * One zone in logical canvas pixels. `interactive` marks the base layer (the
 * lowest web layer) that keeps pointer and remote input; every other zone is decorative.
 */
export type LayerView = {
  id: string;
  name: string;
  x: number;
  y: number;
  width: number;
  height: number;
  zIndex: number;
  content: ContentView | null;
  allowPlacements: boolean;
  allowedKinds: CompositionContentKind[];
  maxTtlSeconds: number;
  interactive: boolean;
};

/** Layers are ordered bottom to top. */
export type CompositionView = { id: string; width: number; height: number; layers: LayerView[] };

export type Presentation =
  | { kind: "media"; releaseDigest: string; item: MediaItem }
  | { kind: "media-schedule"; releaseDigest: string; items: ScheduleItem[] }
  /**
   * `appAccess` pages get an app token for `mediaId` in their URL fragment and read
   * remote input themselves; the node neither forwards remote events nor shows its QR.
   */
  | { kind: "web"; releaseDigest: string; url: string; appAccess: boolean; mediaId?: string }
  | { kind: "composition"; releaseDigest: string; composition: CompositionView }
  | { kind: "unsupported"; releaseDigest: string; presentationKind: PresentationKind; reason: string };

const MAX_CANVAS_SIZE = 7680;
const MAX_LAYERS = 16;
const DEFAULT_FONT_SIZE = 48;
const MAX_FONT_SIZE = 512;
const MAX_STYLE_LENGTH = 64;
const CONTENT_KINDS: CompositionContentKind[] = ["text", "web", "media"];

export function isWebItem(item: ScheduleItem): item is WebItem {
  return "webUrl" in item;
}

/** Maps a signed release to what a plain browser can render. */
export function toPresentation(release: ReleaseEnvelope, artifactUrl: (digest: string) => string): Presentation {
  const presentation = release.payload.presentation;
  const releaseDigest = release.digest;
  if (presentation.kind === "media" && presentation.media) {
    const artifact = release.payload.artifacts[0];
    const element = artifact ? mediaElement(artifact.mediaType) : null;
    if (!artifact || !element) return { kind: "unsupported", releaseDigest, presentationKind: "media", reason: `Unsupported media type ${artifact ? artifact.mediaType : "(none)"}` };
    return { kind: "media", releaseDigest, item: { ...presentation.media.playback, id: artifact.digest, url: artifactUrl(artifact.digest), mediaType: artifact.mediaType, element } };
  }
  if (presentation.kind === "media-schedule" && presentation.mediaSchedule) {
    const items: ScheduleItem[] = [];
    for (const item of presentation.mediaSchedule.items) {
      const startsAt = Date.parse(item.startsAt);
      const endsAt = Date.parse(item.endsAt);
      if (item.web) {
        if (/^https?:\/\//i.test(item.web.url)) items.push({ id: item.id, webUrl: item.web.url, startsAt, endsAt });
        continue;
      }
      const element = item.mediaType ? mediaElement(item.mediaType) : null;
      if (!element || !item.artifactDigest || !item.mediaType) continue;
      items.push({ ...item, url: artifactUrl(item.artifactDigest), mediaType: item.mediaType, element, startsAt, endsAt });
    }
    if (items.length === 0) return { kind: "unsupported", releaseDigest, presentationKind: "media-schedule", reason: "No schedule item is playable in a browser" };
    items.sort((a, b) => (a.startsAt || 0) - (b.startsAt || 0));
    return { kind: "media-schedule", releaseDigest, items };
  }
  if (presentation.kind === "web" && presentation.web && /^https?:\/\//i.test(presentation.web.url)) {
    const { url, appAccess, mediaId } = presentation.web;
    if (appAccess && !mediaId) return { kind: "unsupported", releaseDigest, presentationKind: "web", reason: "App access page has no media id" };
    return appAccess ? { kind: "web", releaseDigest, url, appAccess: true, mediaId } : { kind: "web", releaseDigest, url, appAccess: false };
  }
  if (presentation.kind === "composition" && presentation.composition) {
    const composition = toComposition(presentation.composition, artifactUrl);
    if (typeof composition === "string") return { kind: "unsupported", releaseDigest, presentationKind: "composition", reason: composition };
    return { kind: "composition", releaseDigest, composition };
  }
  return { kind: "unsupported", releaseDigest, presentationKind: presentation.kind, reason: "Release presentation is incomplete" };
}

/** Validates a published composition; returns the reason it cannot render instead when invalid. */
function toComposition(value: CompositionPresentation, artifactUrl: (digest: string) => string): CompositionView | string {
  const { width, height } = value;
  if (!isFiniteNumber(width) || !isFiniteNumber(height) || width < 1 || height < 1 || width > MAX_CANVAS_SIZE || height > MAX_CANVAS_SIZE) return "Composition canvas size is invalid";
  const layers = Array.isArray(value.layers) ? value.layers : [];
  if (layers.length < 1 || layers.length > MAX_LAYERS) return `Composition must have 1 to ${MAX_LAYERS} layers`;
  const seen = new Set<string>();
  const views: LayerView[] = [];
  for (const layer of layers) {
    if (!layer || typeof layer.id !== "string" || layer.id === "" || seen.has(layer.id)) return "Composition layer ids must be unique";
    seen.add(layer.id);
    const { x, y, width: w, height: h, zIndex } = layer;
    if (!isFiniteNumber(x) || !isFiniteNumber(y) || !isFiniteNumber(w) || !isFiniteNumber(h) || !isFiniteNumber(zIndex)
      || x < 0 || y < 0 || w <= 0 || h <= 0 || x + w > width || y + h > height) return `Layer ${layer.id} lies outside the canvas`;
    let content: ContentView | null = null;
    if (layer.content) {
      content = contentView(layer.content, artifactUrl);
      if (!content) return `Layer ${layer.id} content cannot be shown in a browser`;
    }
    views.push({
      id: layer.id,
      name: typeof layer.name === "string" ? layer.name : layer.id,
      x, y, width: w, height: h,
      zIndex: Math.round(zIndex),
      content,
      allowPlacements: layer.allowPlacements === true,
      allowedKinds: Array.isArray(layer.allowedKinds) ? layer.allowedKinds.filter((kind) => CONTENT_KINDS.indexOf(kind) >= 0) : [],
      maxTtlSeconds: isFiniteNumber(layer.maxTtlSeconds) && layer.maxTtlSeconds > 0 ? layer.maxTtlSeconds : 0,
      interactive: false,
    });
  }
  // Stable bottom-to-top order: equal zIndex keeps the published order.
  const ordered = views.map((layer, index) => ({ layer, index })).sort((a, b) => a.layer.zIndex - b.layer.zIndex || a.index - b.index).map((entry) => entry.layer);
  for (const layer of ordered) {
    if (layer.content && layer.content.kind === "web") { layer.interactive = true; break; }
  }
  return { id: typeof value.id === "string" ? value.id : "", width, height, layers: ordered };
}

/**
 * Resolves composition content for rendering, or null when it is malformed or
 * unplayable here: only http(s) pages without credentials and image/video artifacts.
 */
export function contentView(content: CompositionContent, artifactUrl: (digest: string) => string): ContentView | null {
  if (!content || typeof content !== "object") return null;
  const background = styleValue(content.background, "transparent");
  if (content.kind === "text") {
    if (typeof content.text !== "string") return null;
    const fontSize = isFiniteNumber(content.fontSize) && content.fontSize > 0 ? Math.min(content.fontSize, MAX_FONT_SIZE) : DEFAULT_FONT_SIZE;
    return { kind: "text", text: content.text, color: styleValue(content.color, "#ffffff"), background: styleValue(content.background, "rgba(0, 0, 0, 0.6)"), fontSize };
  }
  if (content.kind === "web") {
    const url = typeof content.url === "string" ? safePageUrl(content.url) : null;
    return url ? { kind: "web", url, background } : null;
  }
  if (content.kind === "media") {
    const digest = content.artifactDigest;
    if (typeof digest !== "string" || !/^[0-9a-f]{64}$/.test(digest) || typeof content.mediaType !== "string") return null;
    const element = mediaElement(content.mediaType);
    if (!element) return null;
    return { kind: "media", id: digest, url: artifactUrl(digest), mediaType: content.mediaType, element, fit: content.fit === "fill" ? "fill" : "fit", muted: content.muted !== false, background };
  }
  return null;
}

/** The URL when it is an absolute http(s) URL without userinfo, else null. */
function safePageUrl(value: string): string | null {
  let parsed: URL;
  try { parsed = new URL(value); } catch { return null; }
  if ((parsed.protocol !== "http:" && parsed.protocol !== "https:") || parsed.username !== "" || parsed.password !== "") return null;
  return value;
}

/** Colors are applied as single CSS properties (color/backgroundColor), so only type and length need bounding. */
function styleValue(value: unknown, fallback: string): string {
  return typeof value === "string" && value.trim() !== "" && value.length <= MAX_STYLE_LENGTH ? value : fallback;
}

function isFiniteNumber(value: unknown): value is number {
  return typeof value === "number" && isFinite(value);
}

function mediaElement(mediaType: string): "image" | "video" | null {
  const type = mediaType.toLowerCase().split(";")[0] || "";
  if (type.indexOf("image/") === 0) return "image";
  if (type.indexOf("video/") === 0) return "video";
  return null;
}

/**
 * Appends the app token fragment params to `pageUrl`, keeping its other fragment
 * params and dropping stale `cuelight-token`/`cuelight-api` ones.
 */
export function withAppToken(pageUrl: string, token: string, apiUrl: string): string {
  const hash = pageUrl.indexOf("#");
  const base = hash < 0 ? pageUrl : pageUrl.slice(0, hash);
  const kept = hash < 0 ? [] : pageUrl.slice(hash + 1).split("&").filter((part) => {
    const name = part.split("=")[0];
    return part !== "" && name !== "cuelight-token" && name !== "cuelight-api";
  });
  kept.push(`cuelight-token=${encodeURIComponent(token)}`, `cuelight-api=${encodeURIComponent(apiUrl)}`);
  return `${base}#${kept.join("&")}`;
}

/** The schedule item airing at `now`, or null when the schedule is off air. */
export function scheduledItem<T extends { startsAt?: number; endsAt?: number }>(items: T[], now: number): T | null {
  for (const item of items) {
    if ((item.startsAt || 0) <= now && now < (item.endsAt || 0)) return item;
  }
  return null;
}

/** Milliseconds until the airing item changes, or null when nothing else is scheduled. */
export function nextScheduleChange(items: { startsAt?: number; endsAt?: number }[], now: number): number | null {
  let next = Infinity;
  for (const item of items) {
    if ((item.startsAt || 0) > now) next = Math.min(next, item.startsAt || 0);
    if ((item.endsAt || 0) > now) next = Math.min(next, item.endsAt || 0);
  }
  return next === Infinity ? null : next - now;
}
