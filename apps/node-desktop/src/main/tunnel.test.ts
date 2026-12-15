import { execFileSync } from "node:child_process";
import { createHash, X509Certificate } from "node:crypto";
import { mkdtemp, rm } from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { expect, test, vi } from "vitest";
import { manualJoinSchema, membershipSchema, preferencesSchema, settingsFileSchema } from "../shared/contracts";
import { Layout } from "./layout";
import { NetworkTunnel, verifyTunnel } from "./tunnel";

const electron = vi.hoisted(() => ({
  app: { commandLine: { hasSwitch: vi.fn(() => false) } },
  session: { fromPartition: vi.fn(() => ({ setCertificateVerifyProc: vi.fn(), setProxy: vi.fn(), closeAllConnections: vi.fn() })) },
}));
vi.mock("electron", () => electron);

const tunnel = { host: "guide.test", port: 8471, localPort: 18471, spkiSha256: Buffer.alloc(32).toString("base64") };
const network = { id: "one", name: "One", controlUrl: "https://127.0.0.1:8470", tunnel };

test("a flagless restart retains a tunnel only for the configured membership", async () => {
  const dir = await mkdtemp(path.join(os.tmpdir(), "cuelight-tunnel-"));
  try {
    await new Layout(dir).saveSettings(settingsFileSchema.parse({ networks: [network, { id: "two", name: "Two", controlUrl: "https://other.test" }] }));
    const loaded = await new Layout(dir).loadSettings();
    expect(loaded.networks[0]?.tunnel).toEqual(tunnel);
    expect(loaded.networks[1]).not.toHaveProperty("tunnel");
    expect(preferencesSchema.parse({ networks: [network], tunnel })).not.toHaveProperty("networks");
    expect(manualJoinSchema.parse({ ...network, token: "a".repeat(16), nodeName: "node" })).not.toHaveProperty("tunnel");
  } finally {
    await rm(dir, { recursive: true, force: true });
  }
});

test("rejects broad host rules, remote relay destinations and malformed pins", () => {
  for (const invalid of [{ host: "*.example.org" }, { host: "guide.test, MAP * localhost" }, { host: "guide.test:123" },
    { port: 0 }, { localPort: 65536 }, { localHost: "remote.test" }, { spkiSha256: "junk" }, { spkiSha256: "a".repeat(43) + "=" }]) {
    expect(membershipSchema.safeParse({ ...network, tunnel: { ...tunnel, ...invalid } }).success).toBe(false);
  }
});

test("only a valid leaf for the exact host with the configured SPKI is trusted", async () => {
  const dir = await mkdtemp(path.join(os.tmpdir(), "cuelight-cert-"));
  try {
    const pem = execFileSync("openssl", ["req", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:P-256", "-nodes", "-x509", "-days", "1", "-keyout", path.join(dir, "key.pem"), "-subj", "/CN=guide.test"], { encoding: "utf8", stdio: ["ignore", "pipe", "ignore"] });
    const cert = new X509Certificate(pem);
    const spkiSha256 = createHash("sha256").update(cert.publicKey.export({ type: "spki", format: "der" })).digest("base64");
    const config = { ...tunnel, spkiSha256 };
    const now = Date.parse(cert.validFrom) + 1000;
    expect(verifyTunnel(config, "guide.test", pem, now)).toBe(0);
    expect(verifyTunnel(config, "other.test", pem, now)).toBe(-3);
    expect(verifyTunnel(tunnel, "guide.test", pem, now)).toBe(-2);
    expect(verifyTunnel({ ...config, host: "other.test" }, "other.test", pem, now)).toBe(-2);
    expect(verifyTunnel(config, "guide.test", pem, Date.parse(cert.validTo) + 1)).toBe(-2);
  } finally {
    await rm(dir, { recursive: true, force: true });
  }
});

test("only the assigned session receives the exact HTTPS mapping; launch flags can replace both settings", async () => {
  const scoped = new NetworkTunnel(tunnel);
  try {
    await scoped.start();
    await scoped.prepare("persist:web-pages-one");
    const fromPartition = electron.session.fromPartition;
    expect(fromPartition).toHaveBeenCalledExactlyOnceWith("persist:web-pages-one");
    const web = fromPartition.mock.results[0]!.value;
    const pac = Buffer.from(web.setProxy.mock.calls[0][0].pacScript.split(",")[1], "base64").toString();
    const resolve = new Function(`${pac}; return FindProxyForURL;`)();
    expect(resolve("https://guide.test:8471/guide/")).toMatch(/^PROXY 127\.0\.0\.1:/);
    for (const url of ["https://guide.test:8470/", "https://guide.test:84711/", "https://other.test:8471/", "http://guide.test:8471/"]) expect(resolve(url)).toBe("DIRECT");
    electron.app.commandLine.hasSwitch.mockReturnValue(true);
    const explicit = new NetworkTunnel(tunnel);
    await explicit.start();
    await explicit.prepare("persist:web-pages-two");
    const override = fromPartition.mock.results[1]!.value;
    expect(override.setProxy).not.toHaveBeenCalled();
    expect(override.setCertificateVerifyProc).not.toHaveBeenCalled();
    explicit.close();
  } finally {
    electron.app.commandLine.hasSwitch.mockReturnValue(false);
    scoped.close();
  }
});
