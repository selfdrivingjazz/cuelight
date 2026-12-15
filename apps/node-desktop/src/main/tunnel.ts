import { app, session } from "electron";
import { createHash, X509Certificate } from "node:crypto";
import { once } from "node:events";
import { createServer, type Server } from "node:http";
import { connect } from "node:net";
import type { Membership } from "../shared/contracts";

type Tunnel = NonNullable<Membership["tunnel"]>;

/** Pin only the configured leaf key, not a CA, unrelated names or expired certificates. */
export function verifyTunnel(tunnel: Tunnel, host: string, pem: string, now = Date.now()): number {
  if (host !== tunnel.host) return -3; // Chromium's normal verification
  try {
    const cert = new X509Certificate(pem);
    if (!cert.checkHost(host) || now < Date.parse(cert.validFrom) || now > Date.parse(cert.validTo)) return -2;
    const spki = cert.publicKey.export({ type: "spki", format: "der" });
    return createHash("sha256").update(spki).digest("base64") === tunnel.spkiSha256 ? 0 : -2;
  } catch {
    return -2;
  }
}

/** Chromium's --host-resolver-rules is process-wide. Resolve inside this network's
 * partitions instead, using a PAC rule and a CONNECT relay with one fixed destination.
 * The original URL, cookies, SNI and TLS handshake stay with Chromium. */
export class NetworkTunnel {
  private server?: Server;
  private pacScript?: string;
  private readonly configured = new Set<string>();

  constructor(private readonly tunnel: Tunnel) {}

  async start(): Promise<void> {
    if (app.commandLine.hasSwitch("host-resolver-rules")) return;
    const { host, port, localPort } = this.tunnel;
    const authority = `${host}:${port}`;
    const server = this.server = createServer((_request, response) => response.writeHead(403).end());
    server.on("connect", (request, client, head) => {
      if (request.url !== authority) return client.destroy();
      const upstream = connect(localPort, "127.0.0.1", () => {
        client.write("HTTP/1.1 200 Connection Established\r\n\r\n");
        if (head.length) upstream.write(head);
        client.pipe(upstream).pipe(client);
      });
      client.on("error", () => upstream.destroy()).on("close", () => upstream.destroy());
      upstream.on("error", () => client.destroy()).on("close", () => client.destroy());
    });
    server.listen(0, "127.0.0.1");
    await once(server, "listening");
    const address = server.address();
    if (!address || typeof address === "string") throw new Error("Tunnel resolver did not bind TCP");
    const origin = `https://${port === 443 ? host : authority}/`;
    const pac = `function FindProxyForURL(url, host) { return url.indexOf(${JSON.stringify(origin)}) === 0 ? "PROXY 127.0.0.1:${address.port}" : "DIRECT"; }`;
    this.pacScript = `data:application/x-ns-proxy-autoconfig;base64,${Buffer.from(pac).toString("base64")}`;
  }

  async prepare(partition: string): Promise<void> {
    if (this.configured.has(partition)) return;
    const web = session.fromPartition(partition);
    if (!app.commandLine.hasSwitch("ignore-certificate-errors-spki-list")) {
      web.setCertificateVerifyProc(({ hostname, certificate }, done) => done(verifyTunnel(this.tunnel, hostname, certificate.data)));
    }
    if (this.pacScript) await web.setProxy({ mode: "pac_script", pacScript: this.pacScript });
    this.configured.add(partition);
  }

  close(): void {
    this.server?.close();
    for (const partition of this.configured) {
      const web = session.fromPartition(partition);
      web.setCertificateVerifyProc(null);
      void web.closeAllConnections();
    }
  }
}
