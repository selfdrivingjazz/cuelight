/** Wire types for the browser-node API (see api/openapi.yaml, tag browser-node). */

export type ScreenPreferences = { galleryMode: boolean; uiScale: "auto" | "compact" | "normal" | "large" | "extra-large" };
export type DisplayMetrics = {
  viewportWidth: number;
  viewportHeight: number;
  devicePixelRatio: number;
  outputWidth?: number;
  outputHeight?: number;
  deviceClass: "browser" | "electron" | "android" | "native";
};
export type DisplayMetadata = { title?: string; artist?: string; credit?: string; source?: string };

export type BrowserCredential = {
  nodeId: string;
  token: string;
  expiresAt: string;
  renewAfter: string;
  eventEpoch: string;
};

export type ClaimStarted = {
  claimId: string;
  code: string;
  displayCode: string;
  pollToken: string;
  expiresAt: string;
  pollIntervalSeconds: number;
  pairUrl?: string;
};

export type ClaimStatus =
  | { status: "pending"; expiresAt?: string }
  | { status: "claimed"; credential: BrowserCredential };

export type PresentationKind = "media" | "media-schedule" | "web" | "composition";

export type Assignment = {
  id: string;
  nodeId: string;
  releaseId: string;
  releaseDigest: string;
  desiredGeneration: number;
  presentationKind?: PresentationKind;
  remoteInput?: boolean;
  showQr?: boolean;
  screenPreferences?: ScreenPreferences;
  /** The version control wants this node on; absent means stay put. */
  software?: SoftwareTarget;
};

/** A software-only assignment (no content) has an empty releaseId. */
export type SoftwareTarget = {
  version: string;
  manifestUrl: string;
  artifactsBaseUrl: string;
  /** Set when the node reported updateMethod "android": the APK to hand to the shell. */
  apkUrl?: string;
  apkSha256?: string;
};

export type PlaybackPayload = {
  assetId?: string;
  fit: "fit" | "fill";
  loop: boolean;
  muted: boolean;
  volume: number;
  imageDurationSeconds?: number;
  orientation: number;
  display?: DisplayMetadata;
};

/** A schedule entry: a media artifact, or (with `web`) a live page shown for its duration. */
export type MediaScheduleItem = PlaybackPayload & {
  id: string;
  startsAt: string;
  endsAt: string;
  artifactDigest?: string;
  mediaType?: string;
  web?: { url: string };
};

export type ReleaseArtifact = { digest: string; size: number; mediaType: string };

export type CompositionContentKind = "text" | "web" | "media";

/** Plain text, an http(s) page, or a media artifact; published media carries its artifact digest and type. */
export type CompositionContent = {
  kind: CompositionContentKind;
  text?: string;
  url?: string;
  mediaId?: string;
  artifactDigest?: string;
  mediaType?: string;
  fit?: "fit" | "fill";
  color?: string;
  background?: string;
  fontSize?: number;
  muted?: boolean;
};

/** A zone in logical canvas pixels; `content` is its default, placements may temporarily cover it. */
export type CompositionLayer = {
  id: string;
  name: string;
  x: number;
  y: number;
  width: number;
  height: number;
  zIndex: number;
  content?: CompositionContent;
  allowPlacements: boolean;
  allowedKinds: CompositionContentKind[];
  maxTtlSeconds: number;
};

export type CompositionPresentation = { id: string; width: number; height: number; layers: CompositionLayer[] };

export type ReleaseEnvelope = {
  id: string;
  digest: string;
  payload: {
    presentation: {
      kind: PresentationKind;
      media?: { playback: PlaybackPayload };
      mediaSchedule?: { timezone: string; items: MediaScheduleItem[] };
      web?: { url: string; appAccess?: boolean; mediaId?: string };
      composition?: CompositionPresentation;
    };
    artifacts: ReleaseArtifact[];
  };
};

/** Temporary content in one composition zone until `expiresAt`. */
export type Placement = {
  id: string;
  nodeId: string;
  assignmentId: string;
  zoneId: string;
  content: CompositionContent;
  createdBy: string;
  createdAt: string;
  expiresAt: string;
};

/**
 * Full set of active placements for `assignmentId` (empty when the node has no
 * assignment); `revision` is a monotonic decimal string sent back verbatim as `after`.
 */
export type PlacementSnapshot = { revision: string; assignmentId: string; serverTime: string; placements: Placement[] };

export type AppToken = { token: string; expiresAt: string; apiUrl: string };

export type RemoteSession = {
  sessionId: string;
  token: string;
  remoteUrl: string;
  showQr: boolean;
  expiresAt: string;
};

export type RemoteEvent = {
  sequence: number;
  type: "key" | "text" | "pointer" | "wheel";
  key?: string;
  text?: string;
  x?: number;
  y?: number;
  deltaX?: number;
  deltaY?: number;
  button?: "left" | "right" | "middle";
  state?: "move" | "down" | "up" | "click";
};

export type RemoteEventPage = { events: RemoteEvent[]; nextSequence: number };

export type ContentState = "playing" | "paused" | "ended" | "off_air" | "stale";

export type NodeReport = {
  eventEpoch: string;
  sequence: number;
  desiredGenerationSeen: number;
  observedGeneration: number;
  presentationKind: PresentationKind | null;
  renderingReleaseDigest: string | null;
  candidateReleaseDigest: string | null;
  healthyReleaseDigest: string | null;
  lastKnownGoodReleaseDigest: string | null;
  currentContent?: {
    releaseDigest: string;
    presentationKind: PresentationKind;
    state: ContentState;
    transitionedAt: string;
    itemId?: string;
    assetId?: string;
    positionMs?: number;
    width?: number;
    height?: number;
  };
  display?: DisplayMetrics;
  reportedAt: string;
  conditions: { type: string; status: boolean; reason: string; message?: string }[];
};

export type CapabilityReport = {
  platform: string;
  architecture: string;
  protocolVersion: string;
  rendererVersion: string;
  profileId: string;
  features: string[];
  acceptedMediaTypes: string[];
  outputReady: boolean;
  clockReliable: boolean;
  /** The website-node build version, or the Android shell's versionName. */
  softwareVersion: string;
  updateMethod: "browser" | "android";
};
