import { describe, expect, it } from "vitest";
import { cleanLayer, compositionInput, compositionProblems, contentProblems, secondsRemaining, templateComposition, uniqueLayerId } from "./composition-model";

describe("composition model", () => {
  it("accepts the page-with-banner template and rejects zones outside the canvas or with duplicate ids", () => {
    const draft = templateComposition("base-banner", "Lobby", "https://skylight.local/stream");
    expect(compositionProblems(draft)).toEqual([]);
    const [base, banner] = draft.layers;
    const broken = { ...draft, layers: [base!, { ...banner!, id: "base", y: 900 }] };
    const problems = compositionProblems(broken);
    expect(problems.some((problem) => problem.includes("already used"))).toBe(true);
    expect(problems.some((problem) => problem.includes("extends past"))).toBe(true);
  });

  it("requires open zones to allow a content type and a positive time limit", () => {
    const draft = templateComposition("single", "Solo");
    const problems = compositionProblems({ ...draft, layers: [{ ...draft.layers[0]!, allowedKinds: [], maxTtlSeconds: 0 }] });
    expect(problems).toHaveLength(2);
  });

  it("never sends server-resolved media artifact fields or placement rules of closed zones", () => {
    const layer = cleanLayer({ id: "a", name: " A ", x: 0, y: 0, width: 1, height: 1, zIndex: 0, allowPlacements: false, allowedKinds: ["text"], maxTtlSeconds: Number.NaN, content: { kind: "media", mediaId: "m1", artifactDigest: "d".repeat(64), mediaType: "image/png" } });
    expect(layer).toMatchObject({ name: "A", allowedKinds: [], maxTtlSeconds: 0 });
    expect(layer.content).toEqual({ kind: "media", mediaId: "m1", fit: undefined, muted: true });
  });

  it("keeps literal rgba styles editable and rejects out-of-range channels and CSS expressions", () => {
    expect(contentProblems({ kind: "text", text: "Dinner", color: "rgb(255, 240, 0)", background: "rgba(0,0,0,0.6)" })).toEqual([]);
    for (const color of ["rgb(256,0,0)", "rgba(0,0,0,2)", "rgb(0,0,0,0.5)", "rgba(0,0,0)", "url(https://example.test/pixel)"]) {
      expect(contentProblems({ kind: "text", text: "Dinner", color })).not.toEqual([]);
    }
  });

  it("drops a hidden invalid placement limit after the operator closes a zone", () => {
    const draft = templateComposition("single", "Solo");
    const closed = { ...draft, layers: [{ ...draft.layers[0]!, allowPlacements: false, maxTtlSeconds: 999999.5 }] };
    const input = compositionInput(closed);
    expect(input.layers[0]!.maxTtlSeconds).toBe(0);
    expect(compositionProblems(input)).toEqual([]);
  });

  it("derives unique stable ids and counts down on the server clock", () => {
    expect(uniqueLayerId("Banner", ["banner", "banner-2"])).toBe("banner-3");
    expect(secondsRemaining("2026-01-01T00:01:00Z", Date.parse("2026-01-01T00:00:00Z"), 30_000)).toBe(30);
    expect(secondsRemaining("2026-01-01T00:01:00Z", Date.parse("2026-01-01T00:02:00Z"), 0)).toBe(0);
  });
});
