import { expect, it } from "vitest";
import { BrowserNodeApi } from "./api";
import { MediaLease } from "./media-lease";
import { setVideoSource } from "./video-source";

// Like a browser, resetting src discards the old time before metadata arrives.
class Player extends EventTarget {
  currentTime = 0;
  paused = false;
  autoplay = true;
  private source = "";
  getAttribute(name: string) { return name === "src" ? this.source || null : null; }
  get src() { return this.source; }
  set src(url: string) { this.currentTime = 0; this.source = url; }
}

it.each([true, false])("preserves the playhead across a parent rotation (paused=%s)", async (paused) => {
  let serial = 0;
  const api = new BrowserNodeApi("", async () => Response.json({ token: `cm1.grant${++serial}`, expiresInSeconds: 7200 }));
  const lease = new MediaLease(api, () => 0, () => 0);
  const video = new Player();
  await lease.ensure("parent");
  setVideoSource(video, lease.url("movie"));
  video.currentTime = 4811.25;
  video.paused = paused;
  await lease.ensure("successor");
  setVideoSource(video, lease.url("movie"));
  expect(video.src).toContain("access_token=cm1.grant2");
  video.dispatchEvent(new Event("loadedmetadata"));
  expect(video.currentTime).toBe(4811.25);
  expect(video.autoplay).toBe(!paused);
  setVideoSource(video, lease.url("other"));
  video.dispatchEvent(new Event("loadedmetadata"));
  expect(video.currentTime).toBe(0);
  expect(video.autoplay).toBe(true);
});

it("rotates a fixed-lifetime grant even if the wall clock goes backwards", async () => {
  let monotonic = 0;
  let serial = 0;
  const api = new BrowserNodeApi("", async () => Response.json({ token: `cm1.grant${++serial}`, expiresInSeconds: 7200 }));
  const lease = new MediaLease(api, () => -monotonic, () => monotonic);
  const video = new Player();
  await lease.ensure("parent");
  setVideoSource(video, lease.url("movie"));
  video.currentTime = 4000;
  monotonic = 4000000;
  await lease.ensure("parent");
  setVideoSource(video, lease.url("movie"));
  expect(video.currentTime).toBe(4000);
  monotonic = 7180000;
  expect(await lease.ensure("parent")).toBe(true);
  expect(lease.url("movie")).toContain("access_token=cm1.grant2");
});
