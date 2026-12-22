import { useEffect, useLayoutEffect, useRef, useState } from "react";
import type { CSSProperties } from "react";
import QRCode from "qrcode";
import { BrowserNodeApi } from "./api";
import { BrowserNodeController } from "./controller";
import type { NodeSnapshot, RenderState } from "./controller";
import type { Overlay } from "./placements";
import { isWebItem, nextScheduleChange, scheduledItem } from "./presentation";
import type { CompositionView, ContentView, LayerView, MediaItem, Presentation, ScheduleItem } from "./presentation";
import { appScreenURL, remoteQrLayout, useDisplay, type RemoteQrLayout, type ScreenContext } from "./screen-context";
import { LocalCredentialStorage } from "./storage";
import type { ClaimStarted, DisplayMetadata, RemoteEvent, RemoteSession } from "./types";
import { setVideoSource } from "./video-source";

type Report = (render: RenderState) => void;

export function WebsiteNodeApp({ controller: provided }: { controller?: BrowserNodeController }) {
  const [controller] = useState(() => provided || new BrowserNodeController(new BrowserNodeApi(), new LocalCredentialStorage(), { userAgent: navigator.userAgent }));
  const [snapshot, setSnapshot] = useState<NodeSnapshot>(controller.snapshot);
  const [soundBlocked, setSoundBlocked] = useState(false);
  const videoRef = useRef<HTMLVideoElement | null>(null);
  const display = useDisplay();
  const view = snapshot.view;
  const remoteQr = view.phase === "presenting" && view.assignment.showQr ? remoteQrLayout(display) : undefined;
  useEffect(() => { controller.reportDisplay(display); }, [controller, display, view.phase]);

  useEffect(() => {
    const unsubscribe = controller.subscribe(setSnapshot);
    controller.start();
    return () => { unsubscribe(); controller.stop(); };
  }, [controller]);

  useEffect(() => keepScreenAwake(), []);

  useEffect(() => controller.onRemoteEvent((event) => handleRemoteEvent(event, snapshot, videoRef.current)), [controller, snapshot]);

  // TVs block fullscreen and unmuted playback until a user gesture; the first
  // remote/keyboard/pointer interaction unlocks both.
  useEffect(() => {
    const unlock = () => {
      requestFullscreen();
      const videos = Array.from(document.querySelectorAll<HTMLVideoElement>("video[data-want-sound=\"true\"]"));
      for (const video of videos) {
        video.muted = false;
        void video.play().catch(() => undefined);
      }
      if (videos.length > 0) setSoundBlocked(false);
    };
    window.addEventListener("keydown", unlock);
    window.addEventListener("pointerdown", unlock);
    return () => { window.removeEventListener("keydown", unlock); window.removeEventListener("pointerdown", unlock); };
  }, []);

  const report: Report = (render) => {
    if (view.phase === "presenting") void controller.reportRender(render, view.assignment.desiredGeneration);
  };
  return (
    <main className="node-shell">
      {view.phase === "starting" && <Message title="Starting Cuelight…" />}
      {view.phase === "pairing" && <PairingScreen claim={view.claim} />}
      {view.phase === "idle" && <Message title="Paired with Cuelight" detail="Waiting for an assignment from the controller." small={`Node ${view.nodeId}`} />}
      {view.phase === "presenting" && (
        <PresentationView
          key={`${view.assignment.desiredGeneration}`}
          presentation={view.presentation}
          context={{ version: 1, galleryMode: false, uiScale: "auto", ...view.assignment.screenPreferences, display, remoteQr }}
          overlays={snapshot.overlays}
          report={report}
          videoRef={videoRef}
          onSoundBlocked={setSoundBlocked}
        />
      )}
      {soundBlocked && view.phase === "presenting" && <div className="hint">Press OK or tap to turn on sound</div>}
      {remoteQr && snapshot.remote?.showQr && <RemoteBadge session={snapshot.remote} layout={remoteQr} />}
      {snapshot.offline && <div className="offline" role="status">Reconnecting to Cuelight…</div>}
    </main>
  );
}

function Message({ title, detail, small }: { title: string; detail?: string; small?: string }) {
  return (
    <section className="message">
      <h1>{title}</h1>
      {detail && <p>{detail}</p>}
      {small && <p className="small">{small}</p>}
    </section>
  );
}

function PairingScreen({ claim }: { claim: ClaimStarted }) {
  const qr = useQrCode(claim.pairUrl || "");
  return (
    <section className="pairing" aria-label="Pair this screen">
      <div className="pairing-text">
        <p className="eyebrow">Cuelight · pair this screen</p>
        <h1>Enter this code in the Cuelight controller</h1>
        <p className="code" aria-label="Pairing code">{claim.displayCode}</p>
        <p className="instructions">Open <strong>{claim.pairUrl ? displayUrl(claim.pairUrl) : "the Cuelight controller"}</strong> on your phone or computer, or scan the QR code.</p>
        <p className="small">The code refreshes automatically every few minutes.</p>
      </div>
      {qr && <img className="qr" src={qr} alt="QR code for the pairing page" />}
    </section>
  );
}

function RemoteBadge({ session, layout }: { session: RemoteSession; layout: RemoteQrLayout }) {
  const qr = useQrCode(session.remoteUrl);
  if (!qr) return null;
  const { sizePx, heightPx, marginPx } = layout;
  return <div className="remote-badge" style={{
    width: sizePx, right: marginPx, bottom: marginPx, fontSize: sizePx * .15, lineHeight: `${heightPx - sizePx}px`,
  }}>
    Remote
    <img src={qr} width={sizePx} height={sizePx} alt="QR code" />
  </div>;
}

function PresentationView({ presentation, context, overlays, report, videoRef, onSoundBlocked }: {
  presentation: Presentation;
  context: ScreenContext;
  overlays: Overlay[];
  report: Report;
  videoRef: React.MutableRefObject<HTMLVideoElement | null>;
  onSoundBlocked: (blocked: boolean) => void;
}) {
  if (presentation.kind === "media") return <MediaView item={presentation.item} gallery={context.galleryMode} report={report} videoRef={videoRef} onSoundBlocked={onSoundBlocked} />;
  if (presentation.kind === "media-schedule") return <ScheduleView items={presentation.items} gallery={context.galleryMode} report={report} videoRef={videoRef} onSoundBlocked={onSoundBlocked} />;
  if (presentation.kind === "web") return <WebView url={presentation.url} title={presentation.appAccess ? "Assigned app" : "Assigned website"} focus={presentation.appAccess} context={presentation.appAccess ? context : undefined} report={report} />;
  if (presentation.kind === "composition") return <CompositionStage composition={presentation.composition} overlays={overlays} report={report} onSoundBlocked={onSoundBlocked} />;
  return <Message title="This screen can't show the assigned content" detail={presentation.reason} small={`Presentation: ${presentation.presentationKind}`} />;
}

/**
 * Scales the logical canvas to fit the screen (letterboxed) and stacks its
 * zones. Each zone's default content stays mounted under any placement, so a
 * base page (e.g. Skylight) never reloads when placements come and go.
 */
function CompositionStage({ composition, overlays, report, onSoundBlocked }: { composition: CompositionView; overlays: Overlay[]; report: Report; onSoundBlocked: (blocked: boolean) => void }) {
  const stageRef = useRef<HTMLDivElement | null>(null);
  const [frame, setFrame] = useState({ scale: 0, left: 0, top: 0 });

  useLayoutEffect(() => {
    const fit = () => {
      const stage = stageRef.current;
      if (!stage) return;
      const scale = Math.min(stage.clientWidth / composition.width, stage.clientHeight / composition.height);
      setFrame({ scale, left: (stage.clientWidth - composition.width * scale) / 2, top: (stage.clientHeight - composition.height * scale) / 2 });
    };
    fit();
    window.addEventListener("resize", fit);
    window.addEventListener("orientationchange", fit);
    return () => { window.removeEventListener("resize", fit); window.removeEventListener("orientationchange", fit); };
  }, [composition.width, composition.height]);

  // Focus entering a decorative frame (autofocus, window.focus) is handed back so remote keys keep their target.
  useEffect(() => {
    const guard = () => setTimeout(() => {
      const active = document.activeElement;
      if (active instanceof HTMLIFrameElement && active.getAttribute("data-decorative") === "true") active.blur();
    }, 0);
    window.addEventListener("blur", guard);
    return () => window.removeEventListener("blur", guard);
  }, []);

  useEffect(() => { report({ state: "playing", width: composition.width, height: composition.height }); }, [composition]);

  const overlayByZone = new Map<string, Overlay>();
  for (const overlay of overlays) overlayByZone.set(overlay.zoneId, overlay);
  return (
    <div className="composition-stage" ref={stageRef}>
      <div className="composition-canvas" style={{ width: composition.width, height: composition.height, transform: `translate(${frame.left}px, ${frame.top}px) scale(${frame.scale})` }}>
        {composition.layers.map((layer) => (
          <LayerBox key={layer.id} layer={layer} overlay={overlayByZone.get(layer.id) || null} report={report} onSoundBlocked={onSoundBlocked} />
        ))}
      </div>
    </div>
  );
}

/** One clipped zone: its default content (if any) with the active placement stacked above it. Empty zones are transparent. */
function LayerBox({ layer, overlay, report, onSoundBlocked }: { layer: LayerView; overlay: Overlay | null; report: Report; onSoundBlocked: (blocked: boolean) => void }) {
  const decorative = !layer.interactive;
  return (
    <div className={decorative ? "layer decorative" : "layer"} style={{ left: layer.x, top: layer.y, width: layer.width, height: layer.height, zIndex: layer.zIndex }}>
      {layer.content && (
        <LayerContent
          key="default"
          content={layer.content}
          title={layer.name}
          decorative={decorative}
          covered={overlay !== null}
          onSoundBlocked={onSoundBlocked}
          onError={(message) => report({ state: "off_air", itemId: layer.id, error: message })}
        />
      )}
      {overlay && (
        <div key={`placement-${overlay.id}`} className="layer-overlay">
          <LayerContent content={overlay.content} title={layer.name} decorative covered={false} onSoundBlocked={onSoundBlocked} />
        </div>
      )}
    </div>
  );
}

/**
 * A placement replaces its zone: covered default content is hidden (and its
 * video muted) but stays mounted, so expiry reveals it without a reload. A
 * covered cross-origin page cannot be muted from here; it keeps playing unseen.
 */
function LayerContent({ content, title, decorative, covered, onSoundBlocked, onError }: { content: ContentView; title: string; decorative: boolean; covered: boolean; onSoundBlocked: (blocked: boolean) => void; onError?: (message: string) => void }) {
  const visibility = covered ? "hidden" : undefined;
  if (content.kind === "text") {
    // Plain text child: React escapes it, nothing is parsed as markup.
    return <div className="layer-fill layer-text" style={{ color: content.color, backgroundColor: content.background, fontSize: content.fontSize, visibility }}>{content.text}</div>;
  }
  if (content.kind === "web") {
    return (
      <iframe
        className="layer-fill"
        src={content.url}
        title={title}
        style={{ backgroundColor: content.background, visibility }}
        tabIndex={decorative ? -1 : undefined}
        data-decorative={decorative ? "true" : undefined}
        sandbox={decorative ? "allow-scripts allow-same-origin allow-forms" : undefined}
        allow={decorative ? "autoplay; encrypted-media" : "autoplay; fullscreen; encrypted-media"}
        referrerPolicy="no-referrer"
      />
    );
  }
  const style: CSSProperties = { objectFit: content.fit === "fill" ? "cover" : "contain", backgroundColor: content.background, visibility };
  if (content.element === "image") {
    return <img className="layer-fill" style={style} src={content.url} alt="" draggable={false} onError={() => { if (onError) onError("image failed to load"); }} />;
  }
  return <LayerVideo content={content} style={style} covered={covered} onSoundBlocked={onSoundBlocked} onError={onError} />;
}

function LayerVideo({ content, style, covered, onSoundBlocked, onError }: { content: Extract<ContentView, { kind: "media" }>; style: CSSProperties; covered: boolean; onSoundBlocked: (blocked: boolean) => void; onError?: (message: string) => void }) {
  const ref = useRef<HTMLVideoElement | null>(null);
  useLayoutEffect(() => ref.current ? setVideoSource(ref.current, content.url) : undefined, [content.url]);
  const wasCovered = useRef(covered);
  const wantSound = !content.muted && !covered;

  // Mute while a placement covers the zone; restore sound when it is revealed again.
  useEffect(() => {
    const video = ref.current;
    if (!video || wasCovered.current === covered) return;
    wasCovered.current = covered;
    if (covered) { video.muted = true; return; }
    if (content.muted) return;
    video.muted = false;
    void video.play().catch(() => {
      video.muted = true;
      onSoundBlocked(true);
      void video.play().catch(() => undefined);
    });
  }, [covered]);

  return (
    <video
      ref={ref}
      className="layer-fill"
      style={style}
      autoPlay
      loop
      muted={!wantSound}
      playsInline
      preload="auto"
      tabIndex={-1}
      data-want-sound={wantSound ? "true" : undefined}
      onCanPlay={(event) => {
        const video = event.currentTarget;
        if (!video.paused || !video.autoplay) return;
        video.play().catch(() => {
          // Autoplay with sound is commonly blocked until a gesture: play muted.
          video.muted = true;
          if (wantSound) onSoundBlocked(true);
          void video.play().catch(() => { if (onError) onError("autoplay blocked"); });
        });
      }}
      onError={() => { if (onError) onError("video failed to load or decode"); }}
    />
  );
}

function ScheduleView({ items, gallery, report, videoRef, onSoundBlocked }: { items: ScheduleItem[]; gallery: boolean; report: Report; videoRef: React.MutableRefObject<HTMLVideoElement | null>; onSoundBlocked: (blocked: boolean) => void }) {
  const [now, setNow] = useState(Date.now);
  useEffect(() => {
    const delay = nextScheduleChange(items, now);
    if (delay === null) return;
    // Cap the timer so clock adjustments and very long waits still converge.
    const timer = setTimeout(() => setNow(Date.now()), Math.min(Math.max(delay, 250), 60000));
    return () => clearTimeout(timer);
  }, [items, now]);
  const item = scheduledItem(items, now);
  useEffect(() => { if (!item) report({ state: "off_air" }); }, [item ? item.id : ""]);
  if (!item) return <Message title="Off air" detail="Nothing is scheduled right now." />;
  if (isWebItem(item)) return <WebView key={item.id} url={item.webUrl} title="Scheduled website" report={(state) => report({ ...state, itemId: item.id })} />;
  return <MediaView key={item.id} item={item} gallery={gallery} report={report} videoRef={videoRef} onSoundBlocked={onSoundBlocked} />;
}

function GalleryCredit({ display }: { display: DisplayMetadata }) {
  const attribution = [display.artist, display.credit, display.source].filter(Boolean).join(" · ");
  if (!display.title && !attribution) return null;
  return <aside className="gallery-credit" aria-label="Now playing">
    {display.title && <strong>{display.title}</strong>}
    {attribution && <span>{attribution}</span>}
  </aside>;
}

function MediaView({ item, gallery, report, videoRef, onSoundBlocked }: { item: MediaItem; gallery: boolean; report: Report; videoRef: React.MutableRefObject<HTMLVideoElement | null>; onSoundBlocked: (blocked: boolean) => void }) {
  useLayoutEffect(() => videoRef.current ? setVideoSource(videoRef.current, item.url) : undefined, [videoRef, item.url]);
  const style = mediaStyle(item);
  const reportMedia = (render: RenderState) => report({ ...render, itemId: item.id, assetId: item.assetId });
  const failed = (message: string) => reportMedia({ state: "off_air", error: message });
  return <>
    {item.element === "image" ? <img className="media" style={style} src={item.url} alt="" onLoad={(event) => reportMedia({ state: "playing", width: event.currentTarget.naturalWidth, height: event.currentTarget.naturalHeight })} onError={() => failed("image failed to load")} /> :
    <video
      className="media"
      style={style}
      ref={(element) => {
        videoRef.current = element;
        if (!element) return;
        element.volume = Math.max(0, Math.min(1, item.volume / 100));
        element.dataset.wantSound = item.muted ? "false" : "true";
      }}
      autoPlay
      muted={item.muted}
      loop={item.loop}
      playsInline
      preload="auto"
      onCanPlay={(event) => {
        const video = event.currentTarget;
        if (!video.paused || !video.autoplay) return;
        video.play().catch(() => {
          // Autoplay with sound is commonly blocked until a gesture: play muted.
          video.muted = true;
          onSoundBlocked(!item.muted);
          void video.play().catch(() => failed("autoplay blocked"));
        });
      }}
      onPlaying={(event) => reportMedia({ state: "playing", width: event.currentTarget.videoWidth, height: event.currentTarget.videoHeight, positionMs: Math.round(event.currentTarget.currentTime * 1000) })}
      onPause={(event) => { if (!event.currentTarget.ended) reportMedia({ state: "paused", positionMs: Math.round(event.currentTarget.currentTime * 1000) }); }}
      onEnded={(event) => reportMedia({ state: "ended", positionMs: Math.round(event.currentTarget.currentTime * 1000) })}
      onError={() => failed("video failed to load or decode")}
    />}
    {gallery && item.display && <GalleryCredit display={item.display} />}
  </>;
}

function WebView({ url, title, focus = false, context, report }: { url: string; title: string; focus?: boolean; context?: ScreenContext; report: Report }) {
  const frame = useRef<HTMLIFrameElement>(null);
  const [src] = useState(() => context ? appScreenURL(url, context) : url);
  const sendContext = () => {
    if (context) frame.current?.contentWindow?.postMessage({ type: "cuelight:screen-context", context }, new URL(url).origin);
  };
  useEffect(sendContext, [context, url]);
  // Sites that deny framing don't expose that failure to their parent.
  return <iframe ref={frame} className="web" src={src} title={title} allow="autoplay; fullscreen; encrypted-media" referrerPolicy={focus ? "no-referrer" : "origin"} onLoad={(event) => {
    if (focus) event.currentTarget.contentWindow?.focus();
    sendContext();
    report({ state: "playing" });
  }} />;
}

function handleRemoteEvent(event: RemoteEvent, snapshot: NodeSnapshot, video: HTMLVideoElement | null): void {
  const view = snapshot.view;
  if (view.phase !== "presenting") return;
  const frame = document.querySelector<HTMLIFrameElement>("iframe.web");
  if (view.presentation.kind === "web" || view.presentation.kind === "composition" || frame) {
    // App access pages poll the remote session themselves.
    if (view.presentation.kind === "web" && view.presentation.appAccess) return;
    // Prefer Android's native injector. Other browsers can deliver input to
    // cooperating sites only, and only at the assigned origin.
    // In a composition only the base layer takes input: decorative zones ignore pointers.
    const bridge = window.CuelightAndroid;
    if (bridge && bridge.isAvailable()) bridge.injectInput(JSON.stringify({ events: [event] }));
    else if (frame) frame.contentWindow?.postMessage({ type: "cuelight:input", version: 1, event }, new URL(frame.src).origin);
    return;
  }
  if (!video || event.type !== "key") return;
  if (event.key === "Mute") video.muted = !video.muted;
  else if (event.key === "VolumeUp") { video.muted = false; video.volume = Math.min(1, video.volume + 0.1); }
  else if (event.key === "VolumeDown") video.volume = Math.max(0, video.volume - 0.1);
  else if (event.key === "Enter" || event.key === "Space") { if (video.paused) void video.play().catch(() => undefined); else video.pause(); }
}

function mediaStyle(item: MediaItem): CSSProperties {
  const quarter = item.orientation === 90 || item.orientation === 270;
  return {
    objectFit: item.fit === "fill" ? "cover" : "contain",
    transform: item.orientation ? `rotate(${item.orientation}deg)` : undefined,
    width: quarter ? "100vh" : "100%",
    height: quarter ? "100vw" : "100%",
  };
}

function useQrCode(text: string): string {
  const [dataUrl, setDataUrl] = useState("");
  useEffect(() => {
    let current = true;
    if (!text) { setDataUrl(""); return; }
    QRCode.toDataURL(text, { margin: 4, scale: 10, errorCorrectionLevel: "M" })
      .then((value) => { if (current) setDataUrl(value); })
      .catch(() => { if (current) setDataUrl(""); });
    return () => { current = false; };
  }, [text]);
  return dataUrl;
}

function displayUrl(url: string): string {
  return url.replace(/^https?:\/\//, "");
}

function requestFullscreen(): void {
  const root = document.documentElement as HTMLElement & { webkitRequestFullscreen?: () => void };
  const doc = document as Document & { webkitFullscreenElement?: Element | null };
  if (document.fullscreenElement || doc.webkitFullscreenElement) return;
  if (root.requestFullscreen) void root.requestFullscreen().catch(() => undefined);
  else if (root.webkitRequestFullscreen) root.webkitRequestFullscreen();
}

/** Holds a screen wake lock where supported, re-acquiring after visibility changes. */
function keepScreenAwake(): () => void {
  type WakeLockSentinel = { release(): Promise<void> };
  const wakeLock = (navigator as Navigator & { wakeLock?: { request(type: "screen"): Promise<WakeLockSentinel> } }).wakeLock;
  if (!wakeLock) return () => undefined;
  let sentinel: WakeLockSentinel | null = null;
  const acquire = () => {
    if (document.visibilityState !== "visible") return;
    wakeLock.request("screen").then((value) => { sentinel = value; }).catch(() => undefined);
  };
  acquire();
  document.addEventListener("visibilitychange", acquire);
  return () => {
    document.removeEventListener("visibilitychange", acquire);
    if (sentinel) void sentinel.release().catch(() => undefined);
  };
}
