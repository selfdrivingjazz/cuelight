import { describe, expect, it } from "vitest";
import { cacheState } from "./cache";

const now = Date.parse("2026-12-27T20:00:00Z");
const ago = (seconds: number) => new Date(now - seconds * 1000).toISOString();
const gib = 2 ** 30;
const policy = { enabled: true, maxBytes: 8 * gib, minFreeBytes: 2 * gib, backgroundBytesPerSec: 250_000 };
const report = { usedBytes: 0, reservedBytes: 0, freeBytes: 20 * gib, budgetBytes: 8 * gib, bytesFetched: 0, bytesServed: 0, reclaimedBytes: 0, protectedBytes: 0, files: [], truncated: false };
const cache = (change: object) => ({ nodeId: "n", policy, override: {}, clearPending: false, report, reportedAt: ago(10), ...change });
const status = (seconds: number) => ({ reportedAt: ago(seconds) }) as Parameters<typeof cacheState>[1];

describe("cacheState", () => {
  it("names why a screen is not saving", () => {
    expect(cacheState(cache({}), status(5), now)).toEqual({ offline: false, old: false });
    expect(cacheState(cache({ policy: { ...policy, enabled: false } }), status(5), now).reason).toBe("off");
    expect(cacheState(cache({ report: { ...report, freeBytes: 1.6 * gib } }), status(5), now).reason).toBe("low");
    expect(cacheState(cache({ supported: false }), status(5), now).reason).toBe("old");
    expect(cacheState(cache({ report: undefined, reportedAt: undefined }), status(5), now).reason).toBe("stale");
    expect(cacheState(cache({ supported: true, reportedAt: ago(3600) }), status(5), now).reason).toBe("stale");
  });

  it("separates an unmeasured disk and an unusable report from the switch", () => {
    expect(cacheState(cache({ report: { ...report, freeBytes: 0, diskUnknown: true } }), status(5), now).reason).toBe("unknown");
    expect(cacheState(cache({ supported: false, policy: { ...policy, enabled: false } }), status(5), now)).toEqual({ offline: false, old: true, reason: "off" });
    expect(cacheState(cache({ supported: false }), status(3600), now)).toEqual({ offline: true, old: true, reason: "old" });
  });

  it("waits for the player's limit before reporting saving on", () => {
    for (const budgetBytes of [undefined, 0]) {
      const first = cache({ report: { ...report, budgetBytes } });
      expect(cacheState(first, status(5), now).reason).toBe("pending");
    }
    expect(cacheState(cache({ report }), status(5), now).reason).toBeUndefined();
  });

  it("does not call an unreachable screen old", () => {
    expect(cacheState(cache({ report: undefined, reportedAt: undefined }), status(3600), now)).toEqual({ offline: true, old: false });
    expect(cacheState(cache({ report: undefined, reportedAt: undefined }), null, now)).toEqual({ offline: true, old: false });
  });
});
