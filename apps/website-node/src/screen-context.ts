import { useEffect, useState } from "react";
import { androidBridge } from "./android";
import type { DisplayMetrics, ScreenPreferences } from "./types";

export type ScreenContext = ScreenPreferences & { version: 1; display: DisplayMetrics };

export function readDisplay(): DisplayMetrics {
  const output = androidBridge?.outputResolution?.();
  return {
    viewportWidth: window.innerWidth,
    viewportHeight: window.innerHeight,
    devicePixelRatio: window.devicePixelRatio || 1,
    deviceClass: androidBridge || navigator.userAgent.includes("CuelightNodeAndroid/") ? "android" : "browser",
    ...output,
  };
}

export function useDisplay(): DisplayMetrics {
  const [display, setDisplay] = useState(readDisplay);
  useEffect(() => {
    let resolution: MediaQueryList | undefined;
    const refresh = () => {
      const current = readDisplay();
      setDisplay((previous) =>
        previous.viewportWidth === current.viewportWidth && previous.viewportHeight === current.viewportHeight &&
        previous.devicePixelRatio === current.devicePixelRatio && previous.outputWidth === current.outputWidth &&
        previous.outputHeight === current.outputHeight ? previous : current);
      resolution?.removeListener(refresh);
      resolution = window.matchMedia(`(resolution: ${current.devicePixelRatio}dppx)`);
      resolution.addListener(refresh);
    };
    refresh();
    window.addEventListener("resize", refresh);
    window.addEventListener("cuelight-android-display", refresh);
    return () => {
      resolution?.removeListener(refresh);
      window.removeEventListener("resize", refresh);
      window.removeEventListener("cuelight-android-display", refresh);
    };
  }, []);
  return display;
}

export function appScreenURL(raw: string, context: ScreenContext): string {
  const url = new URL(raw);
  url.searchParams.set("cuelightScreenContext", JSON.stringify(context));
  return url.toString();
}
