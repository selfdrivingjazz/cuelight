export interface WatchdogTiming {
  /** Silence, while everything is reachable, before the app is relaunched. */
  silenceMs: number;
  /** Ceiling for the doubling wait between relaunches that did not help. */
  maxSilenceMs: number;
  /** Silence after which reachability is checked, so an outage is never counted. */
  probeAfterMs: number;
  tickMs: number;
  /** How long control holds a report exchange before it must answer. */
  pollMs: number;
}

export const watchdogTiming: WatchdogTiming = { silenceMs: 3 * 60_000, maxSilenceMs: 60 * 60_000, probeAfterMs: 60_000, tickMs: 30_000, pollMs: 10_000 };

/**
 * Notices an app that used to report to control and went quiet although control
 * and the app are reachable: its renderer is alive, but its guide or session is
 * not. Apps that never report are left alone.
 */
export class AppWatchdog {
  private key?: string;
  private reporting = false;
  private heard = 0;
  private relaunched = -Infinity;
  private broken = -Infinity;
  private wait: number;

  constructor(private readonly timing: WatchdogTiming = watchdogTiming, private readonly now: () => number = () => performance.now()) {
    this.wait = timing.silenceMs;
  }

  /** A document launched. History carries over relaunches of the same assigned app. */
  watch(key: string): void {
    if (key !== this.key) {
      this.key = key;
      this.reporting = false;
      this.relaunched = this.broken = -Infinity;
      this.wait = this.timing.silenceMs;
    }
    this.heard = this.now();
  }

  /** Control accepted a report exchange. Only this shows the app reports at all. */
  reported(): void {
    this.reporting = true;
    this.broken = -Infinity;
    this.alive();
  }

  /**
   * The app cancelled a report it sent `ageMs` ago. A fast reel does that to
   * every long poll before its answer is due, so it is the only sign of life
   * there. One left hanging longer, or any while reports are failing, is not.
   */
  cancelled(ageMs: number): void {
    if (this.reporting && ageMs < this.timing.pollMs && this.now() - this.broken > this.timing.probeAfterMs) this.alive();
  }

  /** A report was refused or never arrived. */
  failed(): void {
    this.broken = this.now();
  }

  private alive(): void {
    this.heard = this.now();
    // One report right after a relaunch proves little; sustained reporting does.
    if (this.heard - this.relaunched > 2 * this.timing.silenceMs) this.wait = this.timing.silenceMs;
  }

  /** True when the app should be relaunched now. `visible` is false while the screen shows something else. */
  async silent(visible: boolean, reachable: () => Promise<boolean>): Promise<boolean> {
    if (!this.reporting) return false;
    if (!visible) this.heard = this.now();
    if (this.now() - this.heard < this.timing.probeAfterMs) return false;
    const key = this.key;
    const heard = this.heard;
    const online = await reachable();
    if (key !== this.key || heard !== this.heard) return false;
    if (!online) this.heard = this.now();
    if (this.now() - this.heard < this.wait) return false;
    this.heard = this.relaunched = this.now();
    this.wait = Math.min(this.wait * 2, this.timing.maxSilenceMs);
    return true;
  }
}
