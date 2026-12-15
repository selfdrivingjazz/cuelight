import type { BrowserNodeApi } from "./api";

/** Page-local: never persist a media URL or hand the enrollment token to a media element. */
export class MediaLease {
  private token = "";
  private renewAt = 0;
  private monotonicRenewAt = 0;

  constructor(private readonly api: BrowserNodeApi, private readonly now: () => number, private readonly monotonicNow: () => number) {}

  readonly url = (digest: string): string => this.api.artifactUrl(this.token, digest);

  get due(): boolean {
    return !!this.token && (this.now() >= this.renewAt || this.monotonicNow() >= this.monotonicRenewAt);
  }

  /** Only a lost/expired grant needs new URLs, not a normal renewal. */
  async ensure(credential: string): Promise<boolean> {
    if (this.token && !this.due) return false;
    const lease = await this.api.mediaToken(credential, this.token);
    const changed = !!this.token && this.token !== lease.token;
    this.token = lease.token;
    const halfLife = lease.expiresInSeconds * 500;
    this.renewAt = this.now() + halfLife;
    this.monotonicRenewAt = this.monotonicNow() + halfLife;
    return changed;
  }
}
