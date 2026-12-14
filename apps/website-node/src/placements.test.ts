import { describe, expect, it } from "vitest";
import { PlacementBoard } from "./placements";
import type { ContentView, LayerView } from "./presentation";
import type { CompositionContent, Placement, PlacementSnapshot } from "./types";

const base: LayerView = { id: "base", name: "Skylight", x: 0, y: 0, width: 1920, height: 1080, zIndex: 0, content: { kind: "web", url: "https://skylight.example/stream", background: "transparent" }, allowPlacements: false, allowedKinds: [], maxTtlSeconds: 0, interactive: true };
const lower: LayerView = { id: "lower", name: "Lower third", x: 0, y: 860, width: 1920, height: 220, zIndex: 10, content: null, allowPlacements: true, allowedKinds: ["text"], maxTtlSeconds: 600, interactive: false };
const resolve = (content: CompositionContent): ContentView | null => (content.kind === "text" && content.text ? { kind: "text", text: content.text, color: "#ffffff", background: "rgba(0, 0, 0, 0.6)", fontSize: 48 } : null);

function placement(id: string, expiresAt: string, overrides: Partial<Placement> = {}): Placement {
  return { id, nodeId: "node-1", assignmentId: "as-1", zoneId: "lower", content: { kind: "text", text: id }, createdBy: "agent", createdAt: "2026-10-03T12:00:00Z", expiresAt, ...overrides };
}

function snapshot(revision: string, serverTime: string, placements: Placement[]): PlacementSnapshot {
  return { revision, assignmentId: "as-1", serverTime, placements };
}

describe("PlacementBoard", () => {
  it("expires on the local monotonic clock from serverTime and never resurrects an expired placement", () => {
    const board = new PlacementBoard("as-1", [base, lower]);
    board.apply(snapshot("7", "2026-10-03T12:00:00Z", [
      placement("p1", "2026-10-03T12:00:30Z"),
      placement("on-base", "2026-10-03T12:00:30Z", { zoneId: "base" }),
      placement("web", "2026-10-03T12:00:30Z", { id: "web", content: { kind: "web", url: "https://example.com/" } }),
    ]), 1000, resolve);
    // Only the text placement in the placement-enabled zone shows; 30 s after receipt it is gone.
    expect(board.active(1000).map((overlay) => overlay.id)).toEqual(["p1"]);
    expect(board.nextDeadline()).toBe(31000);
    expect(board.active(30999).map((overlay) => overlay.id)).toEqual(["p1"]);
    expect(board.active(31000)).toEqual([]);
    // A reconnect replays the same snapshot with a server clock that has barely moved: still expired.
    board.apply(snapshot("7", "2026-10-03T12:00:05Z", [placement("p1", "2026-10-03T12:00:30Z")]), 40000, resolve);
    expect(board.active(40000)).toEqual([]);
  });

  it("lets a newer placement replace the zone, ignores older revisions, and never extends a deadline", () => {
    const board = new PlacementBoard("as-1", [base, lower]);
    board.apply(snapshot("9", "2026-10-03T12:00:00Z", [placement("p1", "2026-10-03T12:01:00Z")]), 0, resolve);
    board.apply(snapshot("10", "2026-10-03T12:00:10Z", [placement("p2", "2026-10-03T12:00:40Z", { createdAt: "2026-10-03T12:00:10Z" })]), 10000, resolve);
    expect(board.active(10000).map((overlay) => overlay.id)).toEqual(["p2"]);
    // Revision 9 sorts before 10 numerically, so the superseded placement stays gone.
    board.apply(snapshot("9", "2026-10-03T12:00:00Z", [placement("p1", "2026-10-03T12:01:00Z")]), 11000, resolve);
    expect(board.active(11000).map((overlay) => overlay.id)).toEqual(["p2"]);
    // A resend computed against an earlier server time would push the deadline out; the earlier deadline holds.
    board.apply(snapshot("10", "2026-10-03T12:00:00Z", [placement("p2", "2026-10-03T12:00:40Z", { createdAt: "2026-10-03T12:00:10Z" })]), 12000, resolve);
    expect(board.nextDeadline()).toBe(40000);
    // Zones are capped at their operator maximum even if the server says otherwise.
    board.apply(snapshot("11", "2026-10-03T12:00:00Z", [placement("p3", "2026-10-03T13:00:00Z", { createdAt: "2026-10-03T12:00:20Z" })]), 50000, resolve);
    expect(board.nextDeadline()).toBe(50000 + 600000);
  });

  it("shows nothing when the feed belongs to another assignment", () => {
    const board = new PlacementBoard("as-1", [base, lower]);
    board.apply(snapshot("3", "2026-10-03T12:00:00Z", [placement("p1", "2026-10-03T12:01:00Z")]), 0, resolve);
    board.apply({ revision: "4", assignmentId: "", serverTime: "2026-10-03T12:00:01Z", placements: [] }, 1000, resolve);
    expect(board.active(1000)).toEqual([]);
  });
});
