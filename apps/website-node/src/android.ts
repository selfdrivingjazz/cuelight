export type AndroidBridge = {
  isAvailable(): boolean;
  injectInput(json: string): number;
  openSetup?: () => void;
  appVersion?: () => string;
  installUpdate?: (json: string) => boolean;
  outputResolution?: () => { outputWidth: number; outputHeight: number } | undefined;
  /** Set only by the node document's capability-gated bridge wrapper. */
  isolatedWebPlacements?: true;
};

type NativeBridge = {
  isAvailable(key: string): boolean;
  injectInput(key: string, json: string): number;
  openSetup(key: string): void;
  appVersion(key: string): string;
  installUpdate(key: string, json: string): boolean;
  outputResolution?: (key: string) => string;
};

declare global {
  interface Window {
    CuelightAndroid?: AndroidBridge;
    CuelightAndroidNative?: NativeBridge;
  }
}

/** Only the trusted main document can read its fragment capability. Web zones cannot. */
function initializeBridge(): AndroidBridge | undefined {
  if (typeof window === "undefined" || window !== window.top) return undefined;
  const native = window.CuelightAndroidNative;
  if (!native) return window.CuelightAndroid;
  const key = new URLSearchParams(window.location.hash.slice(1)).get("cuelight-android-key");
  if (!key || !native.isAvailable(key)) return undefined;
  const bridge: AndroidBridge = Object.freeze({
    isAvailable: () => native.isAvailable(key),
    injectInput: (json: string) => native.injectInput(key, json),
    openSetup: () => native.openSetup(key),
    appVersion: () => native.appVersion(key),
    installUpdate: (json: string) => native.installUpdate(key, json),
    outputResolution: () => {
      const [outputWidth = 0, outputHeight = 0] = (native.outputResolution?.(key) ?? "").split("x").map(Number);
      if (outputWidth > 0 && outputHeight > 0) return { outputWidth, outputHeight };
      return undefined;
    },
    isolatedWebPlacements: true as const,
  });
  window.CuelightAndroid = bridge;
  return bridge;
}

export const androidBridge = initializeBridge();

/** Legacy shells expose their native interface to every frame; only text/media placements are safe there. */
export function supportsWebPlacements(): boolean {
  if (typeof window === "undefined") return true;
  const shell = window.CuelightAndroidNative || window.CuelightAndroid || navigator.userAgent.includes("CuelightNodeAndroid/");
  return !shell || androidBridge?.isolatedWebPlacements === true;
}
