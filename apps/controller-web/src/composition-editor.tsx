import * as React from "react";
import { useQuery } from "@tanstack/react-query";
import { api, readApiResult } from "./api";
import { MediaTargetField } from "./components/MediaPicker";
import { useMediaThumbnail } from "./media-thumbnail";
import { contentKindLabels, textDefaults, type CompositionContent, type CompositionLayer, type ContentKind } from "./composition-model";

/** Composition media layers show images and videos; web pages are entered as URLs. */
export const compositionMediaKinds = ["image", "video"] as const;

export const inputClass = "mt-1 h-9 w-full rounded-md border border-input bg-card px-2.5 text-sm font-normal";

async function getMediaById(mediaId: string) {
  return readApiResult(await api.GET("/media/{mediaId}", { params: { path: { mediaId } } }));
}

/** Looks up a media row by id, sharing the cache key with MediaTargetField. */
export function useMediaById(mediaId: string | undefined) {
  return useQuery({ queryKey: ["controller", "media-detail-lookup", mediaId], queryFn: () => getMediaById(mediaId!), enabled: Boolean(mediaId), staleTime: 30_000 });
}

function useElementWidth<T extends HTMLElement>(): [React.RefObject<T | null>, number] {
  const ref = React.useRef<T | null>(null);
  const [width, setWidth] = React.useState(0);
  React.useLayoutEffect(() => {
    const element = ref.current;
    if (!element) return;
    setWidth(element.clientWidth);
    if (typeof ResizeObserver === "undefined") return;
    const observer = new ResizeObserver(([entry]) => setWidth(entry?.contentRect.width ?? element.clientWidth));
    observer.observe(element);
    return () => observer.disconnect();
  }, []);
  return [ref, width];
}

function MediaLayerPreview({ content }: { content: CompositionContent }) {
  const media = useMediaById(content.mediaId);
  const thumbnail = useMediaThumbnail(media.data);
  if (thumbnail.url) return <img src={thumbnail.url} alt="" className={`absolute inset-0 h-full w-full ${content.fit === "fill" ? "object-cover" : "object-contain"}`} />;
  return <span className="absolute inset-0 flex items-center justify-center p-1 text-center text-[11px] text-white/80">{media.data?.title ?? (content.mediaId ? "Loading media…" : content.artifactDigest ? content.mediaType ?? "Media" : "No media chosen")}</span>;
}

function LayerContentPreview({ content, scale }: { content: CompositionContent; scale: number }) {
  switch (content.kind) {
    case "text": return <span
      className="absolute inset-0 flex items-center overflow-hidden whitespace-pre-wrap break-words"
      style={{ color: content.color || textDefaults.color, background: content.background || textDefaults.background, fontSize: `${Math.max(4, (content.fontSize ?? textDefaults.fontSize) * scale)}px`, lineHeight: 1.2, padding: `${0.5 * (content.fontSize ?? textDefaults.fontSize) * scale}px` }}
    >{content.text}</span>;
    case "web": {
      let host = "";
      try { host = content.url ? new URL(content.url).host : ""; } catch { host = content.url ?? ""; }
      return <span className="absolute inset-0 flex flex-col items-center justify-center gap-0.5 bg-sky-950/80 p-1 text-center text-[11px] text-sky-100"><span className="font-semibold uppercase tracking-wide">Web page</span>{host && <span className="max-w-full truncate font-mono opacity-80">{host}</span>}</span>;
    }
    case "media": return <span className="absolute inset-0 bg-black"><MediaLayerPreview content={content} /></span>;
  }
}

export interface CompositionPreviewProps {
  width: number;
  height: number;
  layers: readonly CompositionLayer[];
  /** Active temporary content by zone id; shown instead of the zone's default content. */
  overrides?: ReadonlyMap<string, CompositionContent>;
  selectedId?: string;
  onSelect?: (layerId: string) => void;
  label: string;
  className?: string;
}

/**
 * Scaled logical canvas: zones are placed by percentage of the canvas and stacked by zIndex,
 * text is scaled with the canvas, empty zones are outlined, and web pages are labelled rather than loaded.
 */
export function CompositionPreview({ width, height, layers, overrides, selectedId, onSelect, label, className }: CompositionPreviewProps) {
  const [ref, renderedWidth] = useElementWidth<HTMLDivElement>();
  const valid = width > 0 && height > 0;
  const scale = valid && renderedWidth ? renderedWidth / width : 0;
  const ordered = layers.map((layer, index) => ({ layer, index })).sort((a, b) => a.layer.zIndex - b.layer.zIndex || a.index - b.index);
  return <div ref={ref} role="img" aria-label={label} className={`relative w-full overflow-hidden rounded-md border border-border bg-[repeating-conic-gradient(hsl(var(--muted))_0_25%,transparent_0_50%)] bg-[length:16px_16px] ${className ?? ""}`} style={{ aspectRatio: valid ? `${width} / ${height}` : "16 / 9" }}>
    {valid && ordered.map(({ layer }) => {
      const override = overrides?.get(layer.id);
      const content = override ?? layer.content;
      const selected = layer.id === selectedId;
      const style: React.CSSProperties = { left: `${(layer.x / width) * 100}%`, top: `${(layer.y / height) * 100}%`, width: `${(layer.width / width) * 100}%`, height: `${(layer.height / height) * 100}%`, zIndex: layer.zIndex };
      const body = <>
        {content && <LayerContentPreview content={content} scale={scale} />}
        <span className={`pointer-events-none absolute left-0 top-0 max-w-full truncate rounded-br px-1 font-mono text-[10px] leading-4 ${selected ? "bg-primary text-primary-foreground" : override ? "bg-status-warning text-black" : "bg-black/60 text-white"}`}>{layer.name || layer.id}{override ? " · live" : ""}</span>
      </>;
      const frame = `absolute block overflow-hidden ${selected ? "outline outline-2 outline-primary" : content ? "" : "outline-dashed outline-1 outline-foreground/40"}`;
      return onSelect
        ? <button key={layer.id} type="button" aria-label={`Select zone ${layer.name || layer.id}`} aria-pressed={selected} className={`${frame} text-left focus-visible:outline focus-visible:outline-2 focus-visible:outline-ring`} style={style} onClick={() => onSelect(layer.id)}>{body}</button>
        : <div key={layer.id} className={frame} style={style}>{body}</div>;
    })}
  </div>;
}

/** Kind-specific fields for one composition content value (zone default or temporary placement). */
export function ContentFields({ content, onChange, disabled, idPrefix }: { content: CompositionContent; onChange: (content: CompositionContent) => void; disabled?: boolean; idPrefix: string }) {
  const set = (patch: Partial<CompositionContent>) => onChange({ ...content, ...patch });
  switch (content.kind) {
    case "text": return <div className="grid gap-3 sm:grid-cols-[minmax(0,1fr)_8rem_10rem_6rem]">
      <label className="block text-sm font-medium sm:col-span-4">Text<textarea id={`${idPrefix}-text`} className="mt-1 min-h-20 w-full rounded-md border border-input bg-card px-2.5 py-2 text-sm font-normal" maxLength={2000} value={content.text ?? ""} disabled={disabled} onChange={(event) => set({ text: event.currentTarget.value })} /></label>
      <span className="hidden sm:block" />
      <label className="block text-sm font-medium">Text color<input className={inputClass} placeholder={textDefaults.color} value={content.color ?? ""} disabled={disabled} onChange={(event) => set({ color: event.currentTarget.value || undefined })} /></label>
      <label className="block text-sm font-medium">Background<input className={inputClass} placeholder="#00000099" value={content.background ?? ""} disabled={disabled} onChange={(event) => set({ background: event.currentTarget.value || undefined })} /></label>
      <label className="block text-sm font-medium">Font size<input className={inputClass} type="number" min={8} max={512} placeholder={String(textDefaults.fontSize)} value={content.fontSize ?? ""} disabled={disabled} onChange={(event) => set({ fontSize: event.currentTarget.value === "" ? undefined : Number(event.currentTarget.value) })} /></label>
    </div>;
    case "web": return <label className="block text-sm font-medium">Page URL<input className={inputClass} type="url" inputMode="url" placeholder="https://skylight.local/stream" value={content.url ?? ""} disabled={disabled} onChange={(event) => set({ url: event.currentTarget.value })} /><span className="mt-1 block text-xs font-normal text-muted-foreground">http or https only; the page loads in this zone on the screen.</span></label>;
    case "media": return <div className="grid gap-3 sm:grid-cols-[minmax(0,1fr)_9rem_auto] sm:items-end">
      <MediaTargetField label="Image or video" value={content.mediaId} kinds={compositionMediaKinds} disabled={disabled} onChange={(media) => set({ mediaId: media?.id })} />
      <label className="block text-sm font-medium">Fit<select className={inputClass} value={content.fit ?? "fit"} disabled={disabled} onChange={(event) => set({ fit: event.currentTarget.value as "fit" | "fill" })}><option value="fit">Fit (letterbox)</option><option value="fill">Fill (crop)</option></select></label>
      <label className="inline-flex h-9 items-center gap-2 text-sm"><input className="h-4 w-4 accent-primary" type="checkbox" checked={content.muted ?? true} disabled={disabled} onChange={(event) => set({ muted: event.currentTarget.checked })} />Muted</label>
    </div>;
  }
}

/** Content type select limited to `kinds`; "none" is offered only when `allowNone` is set. */
export function ContentKindSelect({ value, kinds, onChange, allowNone, disabled, label = "Content" }: { value: ContentKind | ""; kinds: readonly ContentKind[]; onChange: (kind: ContentKind | "") => void; allowNone?: boolean; disabled?: boolean; label?: string }) {
  return <label className="block text-sm font-medium">{label}<select className={inputClass} value={value} disabled={disabled} onChange={(event) => onChange(event.currentTarget.value as ContentKind | "")}>
    {allowNone && <option value="">Transparent (empty)</option>}
    {kinds.map((kind) => <option key={kind} value={kind}>{contentKindLabels[kind]}</option>)}
  </select></label>;
}
