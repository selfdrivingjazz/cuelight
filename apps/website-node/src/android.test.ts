import { afterEach, describe, expect, it, vi } from "vitest";

// These tests exercise module bootstrap after each frame's globals are installed;
// a static import would initialize the bridge before the security boundary exists.

afterEach(() => { vi.unstubAllGlobals(); vi.resetModules(); });

function shellWindow(hash: string, native: object, topLevel = true) {
  const window: Record<string, unknown> = { location: { hash }, CuelightAndroidNative: native };
  window.top = topLevel ? window : {};
  vi.stubGlobal("window", window);
  vi.stubGlobal("navigator", { userAgent: "CuelightNodeAndroid/test" });
  return window;
}

describe("Android web-zone authority", () => {
  it("does not advertise script-capable placements on legacy all-frame bridges", async () => {
    const window: Record<string, unknown> = { CuelightAndroid: { isAvailable: () => true } };
    window.top = window;
    vi.stubGlobal("window", window);
    vi.stubGlobal("navigator", { userAgent: "CuelightNodeAndroid/legacy" });
    expect((await import("./android")).supportsWebPlacements()).toBe(false);
  });

  it("does not grant a raw native interface authority without the main document capability", async () => {
    shellWindow("#cuelight-android-key=forged", { isAvailable: (key: string) => key === "valid" });
    const bridge = await import("./android");
    expect(bridge.androidBridge).toBeUndefined();
    expect(bridge.supportsWebPlacements()).toBe(false);
  });

  it("will not create the privileged wrapper in a child frame even if it claims a capability", async () => {
    const native = { isAvailable: vi.fn(() => true) };
    const window = shellWindow("#cuelight-android-key=claimed", native, false);
    const bridge = await import("./android");
    expect(bridge.androidBridge).toBeUndefined();
    expect(window.CuelightAndroid).toBeUndefined();
    expect(native.isAvailable).not.toHaveBeenCalled();
    expect(bridge.supportsWebPlacements()).toBe(false);
  });

  it("enables web placements only after the trusted top document authenticates", async () => {
    shellWindow("#cuelight-android-key=valid", { isAvailable: (key: string) => key === "valid" });
    expect((await import("./android")).supportsWebPlacements()).toBe(true);
  });
});
