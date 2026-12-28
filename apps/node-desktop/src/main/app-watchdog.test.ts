import { describe, expect, it } from "vitest";
import { AppWatchdog } from "./app-watchdog";

const timing = { silenceMs: 180_000, maxSilenceMs: 720_000, probeAfterMs: 60_000, tickMs: 30_000, pollMs: 10_000 };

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

  it("lets cancelled polls keep a fast reel alive, but not hung or failing reports", async () => {
    const { state, watchdog, run } = harness();
    watchdog.watch("a");
    watchdog.cancelled(1000);
    expect(await run(900_000)).toEqual([]);
    const reel = async (cuts: number, cut: () => void) => {
      let fired = 0;
      for (let n = 0; n < cuts; n++) {
        state.now += 6000;
        cut();
        if (await watchdog.silent(true, async () => true)) fired++;
      }
      return fired;
    };
    watchdog.reported();
    expect(await reel(100, () => watchdog.cancelled(6000))).toBe(0);
    // One failure wears off.
    watchdog.failed();
    expect(await reel(100, () => watchdog.cancelled(6000))).toBe(0);
    expect(await reel(30, () => { watchdog.failed(); watchdog.cancelled(6000); })).toBe(1);
    watchdog.reported();
    expect(await reel(70, () => watchdog.cancelled(20_000))).toBe(1);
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
