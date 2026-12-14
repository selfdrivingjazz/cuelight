import { expect, test } from "vitest";
import { blendInto, canvasTransform, layerRect, livePlacements, parseComposition, parseContent, parsePlacements, stackOrder, type CompositionSpec } from "./composition-model";

const media = `http://127.0.0.1:4321/bridge/v1/media/${"a".repeat(64)}`;

function composition(): CompositionSpec {
  const spec = parseComposition({
    id: "composition-test",
    width: 1920,
    height: 1080,
    layers: [
      { id: "ticker", x: 0, y: 980, width: 1920, height: 100, zIndex: 2, content: { kind: "text", text: "<script>x</script>", fit: "fit", muted: true } },
      { id: "base", x: 0, y: 0, width: 1920, height: 1080, zIndex: 0, content: { kind: "web", url: "https://skylight.example/stream", fit: "fit", muted: true } },
      { id: "logo", x: 1700, y: 0, width: 200, height: 200, zIndex: 2 },
    ],
  });
  if (typeof spec === "string") throw new Error(spec);
  return spec;
}

test("composition requests reject unsafe or malformed layers", () => {
  const valid = composition();
  expect(valid.layers.map((layer) => layer.id)).toEqual(["ticker", "base", "logo"]);
  const layer = { id: "z", x: 0, y: 0, width: 10, height: 10, zIndex: 0 };
  for (const bad of [
    { id: valid.id, width: 10, height: 10, layers: [layer, layer] },
    { id: valid.id, width: 10, height: 10, layers: [{ ...layer, x: 5 }] },
    { id: valid.id, width: 10, height: 10, layers: [{ ...layer, width: Number.NaN }] },
    { id: valid.id, width: 10, height: 10, layers: [{ ...layer, id: "../x" }] },
    { id: valid.id, width: 7681, height: 10, layers: [layer] },
    { id: valid.id, width: 10, height: 10, layers: [] },
  ]) expect(typeof parseComposition(bad)).toBe("string");
});

test("content accepts literal colors and loopback bridge media only", () => {
  expect(parseContent({ kind: "text", text: "hi", color: "rgba(0, 0, 0, 0.6)", background: "#000a" })).toMatchObject({ kind: "text", muted: true, fit: "fit" });
  for (const color of ["url(https://evil.example)", "rgb(256,0,0)", "red;position:fixed", "rgba(1,2,3)"]) {
    expect(typeof parseContent({ kind: "text", text: "hi", color })).toBe("string");
  }
  expect(parseContent({ kind: "media", mediaUrl: media, mediaType: "video/mp4", muted: false })).toMatchObject({ mediaUrl: media, muted: false });
  for (const mediaUrl of [`http://10.0.0.1:4321/bridge/v1/media/${"a".repeat(64)}`, "file:///etc/passwd", `${media}?token=x`, "http://127.0.0.1:4321/other"]) {
    expect(typeof parseContent({ kind: "media", mediaUrl, mediaType: "video/mp4" })).toBe("string");
  }
  expect(typeof parseContent({ kind: "web", url: "javascript:alert(1)" })).toBe("string");
  expect(typeof parseContent({ kind: "text", text: "a\u0000b" })).toBe("string");
});

test("placements bind to known zones, one per zone, and expire locally", () => {
  const spec = composition();
  const placement = (id: string, zoneId: string, expiresAt: string) => ({ id, zoneId, expiresAt, content: { kind: "text", text: id } });
  expect(typeof parsePlacements([placement("a", "missing", "2026-01-01T00:00:00Z")], spec)).toBe("string");
  expect(typeof parsePlacements([placement("a", "logo", "2026-01-01T00:00:00Z"), placement("b", "logo", "2026-01-01T00:00:00Z")], spec)).toBe("string");
  const parsed = parsePlacements([placement("live", "logo", "2026-01-01T00:01:00Z"), placement("gone", "ticker", "2026-01-01T00:00:00Z")], spec);
  if (typeof parsed === "string") throw new Error(parsed);
  const live = livePlacements(parsed, Date.parse("2026-01-01T00:00:00Z"));
  expect([...live.keys()]).toEqual(["logo"]);
});

test("canvas scales uniformly with letterboxing and stacks by zIndex then order", () => {
  const spec = composition();
  const transform = canvasTransform(spec, { width: 1280, height: 1024 });
  expect(transform.scale).toBeCloseTo(1280 / 1920);
  expect(layerRect(spec.layers[1]!, transform)).toEqual({ x: 0, y: 152, width: 1280, height: 720 });
  expect(stackOrder(spec.layers).map((layer) => layer.id)).toEqual(["base", "ticker", "logo"]);
});

test("screenshot blending composes premultiplied layers over the canvas", () => {
  const target = Buffer.from([0, 0, 0, 255, 0, 0, 0, 255]);
  // Opaque pixel replaces; half-transparent white (premultiplied 128) blends.
  blendInto(target, 2, 1, Buffer.from([10, 20, 30, 255, 128, 128, 128, 128]), 2, { x: 0, y: 0, width: 2, height: 1 });
  expect([...target]).toEqual([10, 20, 30, 255, 128, 128, 128, 255]);
});
