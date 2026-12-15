import type { ContentView, LayerView } from "./presentation";
import type { CompositionContent, PlacementSnapshot } from "./types";

/** A placement shown over its zone's default content until `deadline` on the monotonic clock. */
export type Overlay = { id: string; zoneId: string; content: ContentView; deadline: number };

/**
 * Active placements for one assignment's composition. Expiry is local: each
 * snapshot's `serverTime` turns the absolute `expiresAt` into a deadline on the
 * caller's monotonic clock, so overlays expire on time while offline, and wall
 * clock skew or a reconnect neither shortens nor extends them. A placement that
 * expired locally never comes back, and older revisions are ignored.
 */
export class PlacementBoard {
  private revision = "";
  private overlays: Overlay[] = [];
  private readonly expired = new Set<string>();
  private readonly layers = new Map<string, LayerView>();

  constructor(private readonly assignmentId: string, layers: LayerView[]) {
    for (const layer of layers) this.layers.set(layer.id, layer);
  }

  /** Applies a full snapshot received at monotonic time `receivedAt`. */
  apply(snapshot: PlacementSnapshot, receivedAt: number, resolve: (content: CompositionContent) => ContentView | null): void {
    if (!snapshot || snapshot.assignmentId !== this.assignmentId) {
      // The server's active assignment is not the one on screen (yet): nothing of ours is active.
      this.overlays = [];
      return;
    }
    if (typeof snapshot.revision !== "string" || (this.revision && compareRevisions(snapshot.revision, this.revision) < 0)) return;
    this.revision = snapshot.revision;
    const serverNow = Date.parse(snapshot.serverTime);
    const previous = new Map<string, Overlay>();
    for (const overlay of this.overlays) previous.set(overlay.id, overlay);
    const newest = new Map<string, { overlay: Overlay; createdAt: number }>();
    for (const placement of Array.isArray(snapshot.placements) ? snapshot.placements : []) {
      if (!placement || typeof placement.id !== "string" || this.expired.has(placement.id)) continue;
      const layer = this.layers.get(placement.zoneId);
      const content = placement.content;
      if (!layer || !layer.allowPlacements || !content || layer.allowedKinds.indexOf(content.kind) < 0) continue;
      let remaining = Date.parse(placement.expiresAt) - serverNow;
      if (isNaN(remaining)) continue;
      if (layer.maxTtlSeconds > 0) remaining = Math.min(remaining, layer.maxTtlSeconds * 1000);
      if (remaining <= 0) {
        this.expired.add(placement.id);
        continue;
      }
      const createdAt = Date.parse(placement.createdAt) || 0;
      const current = newest.get(layer.id);
      if (current && current.createdAt >= createdAt) continue;
      const known = previous.get(placement.id);
      let overlay: Overlay;
      if (known) {
        // Resent snapshots only tighten a deadline: latency inflates the estimate, never the reverse.
        overlay = { ...known, deadline: Math.min(known.deadline, receivedAt + remaining) };
      } else {
        const view = resolve(content);
        if (!view) continue;
        overlay = { id: placement.id, zoneId: layer.id, content: view, deadline: receivedAt + remaining };
      }
      newest.set(layer.id, { overlay, createdAt });
    }
    this.overlays = [];
    newest.forEach((entry) => { this.overlays.push(entry.overlay); });
  }

  /** Drops overlays whose deadline passed and returns the rest. */
  active(now: number): Overlay[] {
    const live = this.overlays.filter((overlay) => overlay.deadline > now);
    if (live.length !== this.overlays.length) {
      for (const overlay of this.overlays) if (overlay.deadline <= now) this.expired.add(overlay.id);
      this.overlays = live;
    }
    return live;
  }

  /** An expired page lease changes media URLs; routine credential renewal does not. */
  refreshMediaUrls(resolve: (digest: string) => string): void {
    this.overlays = this.overlays.map((overlay) => overlay.content.kind === "media"
      ? { ...overlay, content: { ...overlay.content, url: resolve(overlay.content.id) } }
      : overlay);
  }

  /** The earliest pending deadline, or null when nothing is shown. */
  nextDeadline(): number | null {
    let next: number | null = null;
    for (const overlay of this.overlays) if (next === null || overlay.deadline < next) next = overlay.deadline;
    return next;
  }
}

/** Orders decimal revision strings of any length. */
function compareRevisions(a: string, b: string): number {
  const left = a.replace(/^0+(?=\d)/, "");
  const right = b.replace(/^0+(?=\d)/, "");
  if (left.length !== right.length) return left.length - right.length;
  return left < right ? -1 : left > right ? 1 : 0;
}
