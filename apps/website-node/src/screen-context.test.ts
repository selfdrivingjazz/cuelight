import { expect, test } from "vitest";
import { appScreenURL, remoteQrLayout } from "./screen-context";
import type { DisplayMetrics } from "./types";

test("portrait apps can clear the caption without shrinking the code or using physical pixels", () => {
  const display: DisplayMetrics = {
    viewportWidth: 1080, viewportHeight: 1920, devicePixelRatio: 2,
    outputWidth: 2160, outputHeight: 3840, deviceClass: "android",
  };
  const url = new URL(appScreenURL("https://guide.example/", {
    version: 1, display, galleryMode: false, uiScale: "auto", remoteQr: remoteQrLayout(display),
  }));
  const { remoteQr } = JSON.parse(url.searchParams.get("cuelightScreenContext")!);
  expect(remoteQr.sizePx).toBe(151);
  expect(remoteQr.heightPx - remoteQr.sizePx).toBeGreaterThanOrEqual(30);
  expect(remoteQr.heightPx + remoteQr.marginPx).toBeLessThan(display.viewportWidth / 5);
});
