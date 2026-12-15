import type { BrowserNodeApi } from "./api";

/** Page-local: never persist a media URL or hand the enrollment token to a media element. */
export class MediaLease {
  private token = "";
  private parent = "";
  private renewAt = 0;
  private monotonicRenewAt = 0;

  constructor(private readonly api: BrowserNodeApi, private readonly now: () => number, private readonly monotonicNow: () => number) {}

  readonly url = (digest: string): string => this.api.artifactUrl(this.token, digest);

  /** Rotation immediately invalidates all grants of the old credential.
   * Otherwise refresh before expiry, allowing two normal long polls. */
  async ensure(credential: string): Promise<boolean> {
    const start = this.now();
    const monotonicStart = this.monotonicNow();
    if (this.token && this.parent === credential && start < this.renewAt && monotonicStart < this.monotonicRenewAt) return false;
    const lease = await this.api.mediaToken(credential);
    const changed = !!this.token && this.token !== lease.token;
    this.parent = credential;
    this.token = lease.token;
    const ttl = lease.expiresInSeconds * 1000;
    const refreshIn = ttl - Math.min(60000, ttl / 2);
    this.renewAt = start + refreshIn;
    this.monotonicRenewAt = monotonicStart + refreshIn;
    return changed;
  }
}
