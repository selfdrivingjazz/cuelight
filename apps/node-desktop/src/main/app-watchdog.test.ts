import { describe, expect, it } from "vitest";
import { AppWatchdog } from "./app-watchdog";

const timing = { silenceMs: 180_000, maxSilenceMs: 720_000, probeAfterMs: 60_000, tickMs: 30_000 };

function harness() {
  const state = { now: 0, online: true };
  const watchdog = new AppWatchdog(timing, () => state.now);
  /** Runs ticks for `ms` and returns how long after the start each relaunch fired. */
  const run = async (ms: number, visible = true) => {
    const fired: number[] = [];
    for (let passed = timing.tickMs; passed <= ms; passed += timing.tickMs) {
      state.now += timing.tickMs;
      if (await watchdog.silent(visible, async () => state.online)) fired.push(passed);
    }
    return fired;
  };
  return { state, watchdog, run };
}

describe("AppWatchdog", () => {
  it("leaves a page that never reports alone", async () => {
    const { watchdog, run } = harness();
    watchdog.watch("a");
    expect(await run(3_600_000)).toEqual([]);
  });

  it("counts only reachable silence, so an outage gets a full grace period afterwards", async () => {
    const { state, watchdog, run } = harness();
    watchdog.watch("a");
    watchdog.reported();
    state.online = false;
    expect(await run(900_000)).toEqual([]);
    state.online = true;
    expect(await run(180_000)).toEqual([180_000]);
  });

  it("backs off across relaunches that stay silent or report only once", async () => {
    const { watchdog, run } = harness();
    watchdog.watch("a");
    watchdog.reported();
    expect(await run(180_000)).toEqual([180_000]);
    watchdog.watch("a");
    expect(await run(360_000)).toEqual([360_000]);
    watchdog.watch("a");
    watchdog.reported();
    expect(await run(720_000)).toEqual([720_000]);
  });

  it("lets sequences keep a fast reel alive only while exchanges are not refused", async () => {
    const { state, watchdog, run } = harness();
    watchdog.watch("a");
    watchdog.sequenced();
    expect(await run(900_000)).toEqual([]);
    watchdog.reported();
    const reel = async (cuts: number, rejected: boolean) => {
      let fired = 0;
      for (let cut = 0; cut < cuts; cut++) {
        state.now += 6000;
        if (rejected) watchdog.rejected();
        watchdog.sequenced();
        if (await watchdog.silent(true, async () => true)) fired++;
      }
      return fired;
    };
    expect(await reel(100, false)).toBe(0);
    // One refusal wears off; refusals on every cut do not.
    watchdog.rejected();
    expect(await reel(100, false)).toBe(0);
    expect(await reel(30, true)).toBe(1);
  });

  it("forgets the history for another assignment and ignores a hidden screen", async () => {
    const { watchdog, run } = harness();
    watchdog.watch("a");
    watchdog.reported();
    expect(await run(900_000, false)).toEqual([]);
    watchdog.watch("b");
    expect(await run(900_000)).toEqual([]);
  });
});
