type Video = Pick<HTMLVideoElement, "getAttribute" | "src" | "currentTime" | "paused" | "autoplay" | "addEventListener" | "removeEventListener">;

/** Install the source imperatively: by the time React commits a new src the
 * element may already have reset its playhead. Only the query (grant) may
 * change for an in-place resume; a different artifact starts at zero. */
export function setVideoSource(video: Video, source: string): (() => void) | undefined {
  const old = video.getAttribute("src");
  if (old === source) return;
  const sameArtifact = old !== null && old.split("?", 1)[0] === source.split("?", 1)[0];
  const position = sameArtifact ? video.currentTime : 0;
  video.autoplay = !(position > 0 && video.paused);
  video.src = source;
  if (position > 0) {
    const resume = () => { video.currentTime = position; };
    video.addEventListener("loadedmetadata", resume, { once: true });
    return () => video.removeEventListener("loadedmetadata", resume);
  }
}
