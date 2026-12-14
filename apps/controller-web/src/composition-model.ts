import type { components } from "@cuelight/api-client";

export type Composition = components["schemas"]["Composition"];
export type CompositionInput = components["schemas"]["CompositionInput"];
export type CompositionLayer = components["schemas"]["CompositionLayer"];
export type CompositionContent = components["schemas"]["CompositionContent"];
export type ContentKind = CompositionContent["kind"];

export const contentKinds: readonly ContentKind[] = ["text", "web", "media"];
export const contentKindLabels: Record<ContentKind, string> = { text: "Text", web: "Web page", media: "Image or video" };

export const compositionLimits = {
  minLayers: 1,
  maxLayers: 16,
  maxCanvas: 7680,
  maxNameLength: 200,
  maxLayerNameLength: 120,
  maxLayerIdLength: 64,
  maxTextLength: 2000,
  minFontSize: 8,
  maxFontSize: 512,
  maxZIndex: 10000,
  maxUrlLength: 2048,
  maxTtlSeconds: 7 * 24 * 60 * 60,
} as const;

/** Text defaults the renderers apply when a text layer leaves a style unset. */
export const textDefaults = { color: "#ffffff", background: "rgba(0, 0, 0, 0.6)", fontSize: 48 } as const;

const layerIdPattern = /^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$/;
const colorPattern = /^(#([0-9a-fA-F]{3,4}|[0-9a-fA-F]{6}|[0-9a-fA-F]{8})|transparent)$/;
const rgbColorPattern = /^rgba?\(\s*(\d{1,3})\s*,\s*(\d{1,3})\s*,\s*(\d{1,3})\s*(?:,\s*(?:0|1|0?\.\d{1,4}|1\.0{1,4})\s*)?\)$/;

function isCompositionColor(value: string): boolean {
  if (colorPattern.test(value)) return true;
  const match = rgbColorPattern.exec(value);
  return Boolean(match && value.startsWith("rgba(") === (value.split(",").length === 4) && match.slice(1, 4).every((channel) => Number(channel) <= 255));
}

/** A layer id derived from its name, unique among `taken` ("banner", "banner-2", …). Ids never change once saved. */
export function uniqueLayerId(name: string, taken: Iterable<string>): string {
  const used = new Set(taken);
  const base = name.toLowerCase().normalize("NFKD").replace(/[^a-z0-9]+/g, "-").replace(/^-+|-+$/g, "").slice(0, compositionLimits.maxLayerIdLength - 4) || "zone";
  if (!used.has(base)) return base;
  for (let suffix = 2; ; suffix += 1) {
    const candidate = `${base}-${suffix}`;
    if (!used.has(candidate)) return candidate;
  }
}

export function defaultContent(kind: ContentKind): CompositionContent {
  switch (kind) {
    case "text": return { kind, text: "" };
    case "web": return { kind, url: "" };
    case "media": return { kind, fit: "fit", muted: true };
  }
}

/** Keeps only the fields that belong to the content kind and drops empty optional values; server-resolved artifact fields are never sent back. */
export function cleanContent(content: CompositionContent): CompositionContent {
  const optionalText = (value: string | undefined) => value?.trim() ? value.trim() : undefined;
  switch (content.kind) {
    case "text": return { kind: "text", text: content.text ?? "", color: optionalText(content.color), background: optionalText(content.background), fontSize: content.fontSize };
    case "web": return { kind: "web", url: (content.url ?? "").trim() };
    case "media": return { kind: "media", mediaId: content.mediaId, fit: content.fit, muted: content.muted ?? true };
  }
}

export function cleanLayer(layer: CompositionLayer): CompositionLayer {
  const allowPlacements = layer.allowPlacements;
  return {
    id: layer.id,
    name: layer.name.trim(),
    x: layer.x,
    y: layer.y,
    width: layer.width,
    height: layer.height,
    zIndex: layer.zIndex,
    content: layer.content ? cleanContent(layer.content) : undefined,
    allowPlacements,
    allowedKinds: allowPlacements ? contentKinds.filter((kind) => layer.allowedKinds.includes(kind)) : [],
    maxTtlSeconds: allowPlacements ? layer.maxTtlSeconds : 0,
  };
}

export function compositionInput(draft: CompositionInput): CompositionInput {
  return { name: draft.name.trim(), description: draft.description?.trim() || undefined, width: draft.width, height: draft.height, layers: draft.layers.map(cleanLayer) };
}

/** True for absolute http(s) URLs without embedded credentials, the only web content the renderers load. */
export function isAllowedWebUrl(value: string): boolean {
  let url: URL;
  try { url = new URL(value); } catch { return false; }
  return (url.protocol === "http:" || url.protocol === "https:") && !url.username && !url.password && value.length <= compositionLimits.maxUrlLength;
}

/** Problems with one content value, phrased for the operator. */
export function contentProblems(content: CompositionContent): string[] {
  const problems: string[] = [];
  if (content.kind === "text") {
    if (!content.text?.trim()) problems.push("needs text");
    else if (content.text.length > compositionLimits.maxTextLength) problems.push(`text is longer than ${compositionLimits.maxTextLength} characters`);
    if (content.fontSize !== undefined && !(Number.isFinite(content.fontSize) && content.fontSize >= compositionLimits.minFontSize && content.fontSize <= compositionLimits.maxFontSize)) problems.push(`font size must be between ${compositionLimits.minFontSize} and ${compositionLimits.maxFontSize}`);
    for (const [field, value] of [["text color", content.color], ["background", content.background]] as const) {
      if (value?.trim() && !isCompositionColor(value.trim())) problems.push(`${field} must be a hex, rgb(), rgba() color, or “transparent”`);
    }
  }
  if (content.kind === "web" && !isAllowedWebUrl(content.url ?? "")) problems.push("needs an http(s) URL without a username or password");
  if (content.kind === "media" && !content.mediaId) problems.push("needs an image or video");
  return problems;
}

/** Client-side mirror of the controller's composition validation, so the form explains problems before saving. */
export function compositionProblems(draft: CompositionInput): string[] {
  const problems: string[] = [];
  const { width, height, layers } = draft;
  if (!draft.name.trim()) problems.push("Name the composition.");
  const canvasOk = (value: number) => Number.isInteger(value) && value >= 1 && value <= compositionLimits.maxCanvas;
  if (!canvasOk(width) || !canvasOk(height)) problems.push(`Canvas width and height must be whole numbers from 1 to ${compositionLimits.maxCanvas}.`);
  if (layers.length < compositionLimits.minLayers || layers.length > compositionLimits.maxLayers) problems.push(`A composition needs ${compositionLimits.minLayers} to ${compositionLimits.maxLayers} zones.`);
  const ids = new Set<string>();
  for (const [index, layer] of layers.entries()) {
    const label = `Zone ${index + 1}${layer.name.trim() ? ` (${layer.name.trim()})` : ""}`;
    if (!layer.name.trim()) problems.push(`${label} needs a name.`);
    else if ([...layer.name.trim()].length > compositionLimits.maxLayerNameLength) problems.push(`${label} name is longer than ${compositionLimits.maxLayerNameLength} characters.`);
    if (!layerIdPattern.test(layer.id)) problems.push(`${label} ID must start with a letter or number and use only letters, numbers, dots, dashes, or underscores (64 at most).`);
    else if (ids.has(layer.id)) problems.push(`${label} ID “${layer.id}” is already used.`);
    ids.add(layer.id);
    const numbers = [layer.x, layer.y, layer.width, layer.height, layer.zIndex];
    if (!numbers.every(Number.isFinite)) { problems.push(`${label} has an invalid number.`); continue; }
    if (layer.x < 0 || layer.y < 0) problems.push(`${label} position cannot be negative.`);
    if (layer.width <= 0 || layer.height <= 0) problems.push(`${label} needs a positive width and height.`);
    else if (canvasOk(width) && canvasOk(height) && (layer.x + layer.width > width || layer.y + layer.height > height)) problems.push(`${label} extends past the ${width}×${height} canvas.`);
    if (!Number.isInteger(layer.zIndex) || Math.abs(layer.zIndex) > compositionLimits.maxZIndex) problems.push(`${label} stacking order must be a whole number from −${compositionLimits.maxZIndex} to ${compositionLimits.maxZIndex}.`);
    if (layer.content) for (const problem of contentProblems(layer.content)) problems.push(`${label} default content ${problem}.`);
    if (layer.allowPlacements) {
      if (!layer.allowedKinds.length) problems.push(`${label} allows placements but no content types.`);
      if (!Number.isInteger(layer.maxTtlSeconds) || layer.maxTtlSeconds < 1 || layer.maxTtlSeconds > compositionLimits.maxTtlSeconds) problems.push(`${label} maximum placement time must be 1 to ${compositionLimits.maxTtlSeconds} seconds.`);
    }
  }
  return problems;
}

function layer(fields: Pick<CompositionLayer, "id" | "name" | "x" | "y" | "width" | "height" | "zIndex"> & Partial<CompositionLayer>): CompositionLayer {
  return { allowPlacements: false, allowedKinds: [], maxTtlSeconds: 3600, ...fields };
}

export type CompositionTemplate = "base-banner" | "single";
export const compositionTemplates: Record<CompositionTemplate, { label: string; description: string }> = {
  "base-banner": { label: "Full-screen page with a banner", description: "A persistent web page (for example a Skylight stream) with a bottom banner zone that accepts temporary text, images, video, or pages." },
  single: { label: "One full-screen zone", description: "A single zone covering the canvas." },
};

/** A 1920×1080 starting layout. The page template's base zone shows `baseUrl`, or stays transparent until one is set. */
export function templateComposition(template: CompositionTemplate, name: string, baseUrl = ""): CompositionInput {
  const width = 1920;
  const height = 1080;
  const layers = template === "base-banner"
    ? [
        layer({ id: "base", name: "Base page", x: 0, y: 0, width, height, zIndex: 0, content: baseUrl.trim() ? { kind: "web", url: baseUrl.trim() } : undefined }),
        layer({ id: "banner", name: "Banner", x: 0, y: 864, width, height: 216, zIndex: 10, allowPlacements: true, allowedKinds: ["text", "media", "web"], maxTtlSeconds: 3600 }),
      ]
    : [layer({ id: "main", name: "Main", x: 0, y: 0, width, height, zIndex: 0, allowPlacements: true, allowedKinds: ["text", "media", "web"], maxTtlSeconds: 3600 })];
  return { name, width, height, layers };
}

/** A new zone below the existing ones: a quarter-height strip above everything else. */
export function newLayer(draft: Pick<CompositionInput, "width" | "height" | "layers">): CompositionLayer {
  const name = `Zone ${draft.layers.length + 1}`;
  const height = Math.max(1, Math.round(draft.height / 4));
  const zIndex = draft.layers.reduce((top, item) => Math.max(top, item.zIndex), -1) + 1;
  return layer({ id: uniqueLayerId(name, draft.layers.map((item) => item.id)), name, x: 0, y: draft.height - height, width: draft.width, height, zIndex });
}

/** Seconds until `expiresAt`, measured on the controller clock (`serverOffsetMs` = server − local). */
export function secondsRemaining(expiresAt: string, nowMs: number, serverOffsetMs: number): number {
  const expiry = Date.parse(expiresAt);
  if (Number.isNaN(expiry)) return 0;
  return Math.max(0, Math.ceil((expiry - (nowMs + serverOffsetMs)) / 1000));
}

export function formatCountdown(seconds: number): string {
  if (seconds <= 0) return "expired";
  const hours = Math.floor(seconds / 3600);
  const minutes = Math.floor((seconds % 3600) / 60);
  const rest = seconds % 60;
  if (hours) return `${hours}h ${String(minutes).padStart(2, "0")}m`;
  return minutes ? `${minutes}m ${String(rest).padStart(2, "0")}s` : `${rest}s`;
}

export function contentSummary(content: CompositionContent | undefined, mediaTitle?: string): string {
  if (!content) return "Transparent";
  switch (content.kind) {
    case "text": return content.text?.trim() ? `Text: ${content.text.trim()}` : "Text";
    case "web": return content.url ? `Web: ${content.url}` : "Web page";
    case "media": return mediaTitle ? `Media: ${mediaTitle}` : "Image or video";
  }
}
