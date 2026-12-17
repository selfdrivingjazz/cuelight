// Linux, Node 24. Run explicitly with xvfb-run -a node --test <this file>.
// Requires Docker (postgres:17-alpine), ffmpeg, built desktop + sidecars,
// bin/cuelight-control and a built sibling cuelight-cable (or CABLE_CHECKOUT).
// All credentials, media and clocks belong to a new disposable stack.
import assert from "node:assert/strict";
import { execFileSync, spawn } from "node:child_process";
import { randomBytes, randomUUID } from "node:crypto";
import { once } from "node:events";
import { mkdtempSync, readFileSync, rmSync, statSync, writeFileSync } from "node:fs";
import { connect, createServer } from "node:net";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { test } from "node:test";
import { setTimeout as delay } from "node:timers/promises";
import { setDefaultCACertificates } from "node:tls";
import { parseEnv } from "node:util";
import { chromium } from "@playwright/test";

const desktop = resolve(import.meta.dirname, "..");
const cable = process.env.CABLE_CHECKOUT ?? resolve(desktop, "../../../cuelight-cable");
const control = resolve(desktop, "../../bin/cuelight-control");
const player = join(desktop, `resources/bin/linux-${process.arch}/cuelight-player`);
const host = "127.0.0.1";

async function until(label, condition, timeout = 15_000) {
  const end = Date.now() + timeout;
  do {
    const result = await condition();
    if (result) return result;
    await delay(100);
  } while (Date.now() < end);
  assert.fail(`Timed out: ${label}`);
}

async function port() {
  const server = createServer().listen(0, host);
  await once(server, "listening");
  const { port } = server.address();
  await new Promise(resolve => server.close(resolve));
  return port;
}

// Break both HTTP and mTLS connections without changing browser or machine
// networking. In particular, an in-progress media response must not survive.
async function gate(cleanup, target) {
  const sockets = new Set();
  let online = true;
  const server = createServer(client => {
    if (!online) return client.destroy();
    const upstream = connect(target, host);
    for (const socket of [client, upstream]) {
      sockets.add(socket);
      socket.on("error", () => socket.destroy());
      socket.on("close", () => { sockets.delete(socket); client.destroy(); upstream.destroy(); });
    }
    client.pipe(upstream).pipe(client);
  }).listen(0, host);
  await once(server, "listening");
  function enable(value) {
    online = value;
    if (!online) for (const socket of sockets) socket.destroy();
  }
  cleanup.defer(() => { enable(false); server.close(); });
  return { port: server.address().port, enable };
}

function service(cleanup, command, args, env, cwd) {
  const child = spawn(command, args, { env, cwd, stdio: "ignore" });
  const stop = async () => {
    if (child.exitCode !== null || child.signalCode !== null) return;
    const exit = once(child, "exit");
    child.kill();
    const timer = setTimeout(() => child.kill("SIGKILL"), 3000);
    await exit;
    clearTimeout(timer);
  };
  cleanup.defer(stop);
  return stop;
}

async function request(url, token, body, method = "POST", headers = {}) {
  const response = await fetch(url, {
    method, signal: AbortSignal.timeout(10_000), redirect: "error",
    headers: { "Idempotency-Key": randomUUID(), ...(token && { Authorization: `Bearer ${token}` }),
      ...(body && { "Content-Type": "application/json" }), ...headers },
    body: Buffer.isBuffer(body) ? body : JSON.stringify(body),
  });
  assert.ok(response.ok, `${method} ${new URL(url).pathname}: ${response.status}`);
  if (response.status !== 204) return response.json();
}

async function publish(api, dir, width) {
  const name = `test-${width}.mp4`, file = join(dir, name);
  execFileSync("ffmpeg", ["-v", "error", "-f", "lavfi", "-i", `testsrc2=size=${width}x180:rate=24:duration=6`, "-c:v", "libx264", "-movflags", "+faststart", file]);
  const bytes = readFileSync(file);
  const upload = await api("uploads", { name, length: bytes.length, mediaType: "video/mp4" });
  await api(`uploads/${upload.id}`, bytes, "PATCH", { "Content-Type": "application/offset+octet-stream", "Upload-Offset": "0" });
  const asset = await api(`uploads/${upload.id}/complete`);
  return api("media", { assetId: asset.id, title: name, tags: [], playback: { fit: "fit", loop: true, muted: true, volume: 0, orientation: 0 } });
}

test("Cable crosses a cut with both services unreachable and stops serving revoked bytes", async t => {
  const dir = mkdtempSync(join(tmpdir(), "cue-assets-"));
  const cleanup = new AsyncDisposableStack();
  t.after(() => cleanup.disposeAsync());
  cleanup.defer(() => rmSync(dir, { recursive: true, force: true }));
  const env = { HOME: dir, PATH: process.env.PATH, DISPLAY: process.env.DISPLAY, XAUTHORITY: process.env.XAUTHORITY };
  const password = randomBytes(24).toString("hex");
  const container = execFileSync("docker", ["run", "-d", "--rm", "-p", `${host}::5432`, "-e", "POSTGRES_PASSWORD", "postgres:17-alpine"],
    { env: { ...process.env, POSTGRES_PASSWORD: password }, encoding: "utf8" }).trim();
  cleanup.defer(() => execFileSync("docker", ["rm", "-f", container]));
  const db = execFileSync("docker", ["port", container, "5432/tcp"], { encoding: "utf8" }).trim();
  const serverPort = await port(), server = await gate(cleanup, serverPort), controlUrl = `https://${host}:${server.port}`;
  const cablePort = await port(), guide = await gate(cleanup, cablePort), origin = `http://${host}:${guide.port}`;
  execFileSync(control, ["init", "--dir", dir, "--ip", host, "--listen", `${host}:${serverPort}`, "--public-url", controlUrl]);
  const ca = join(dir, "tls/server-root.pem");
  setDefaultCACertificates([readFileSync(ca, "utf8")]);
  const controlEnv = { ...env, ...parseEnv(readFileSync(join(dir, "cuelight-control.env"), "utf8")), CUELIGHT_CONTROL_UPDATE_CHECK: "off",
    CUELIGHT_CONTROL_DATABASE_URL: `postgres://postgres:${password}@${db}/postgres?sslmode=disable` };
  await until("PostgreSQL", async () => {
    const probe = spawn("docker", ["exec", container, "pg_isready", "-h", host, "-U", "postgres", "-q"]);
    return (await once(probe, "exit"))[0] === 0;
  });
  service(cleanup, control, ["serve"], controlEnv);
  const ready = url => until(url, () => fetch(url, { signal: AbortSignal.timeout(1000) }).then(r => r.ok, () => false));
  await ready(`${controlUrl}/health`);
  const issue = scopes => JSON.parse(execFileSync(control, ["admin", "token", "create", "--scopes", scopes], { env: controlEnv })).secret;
  const admin = issue("security_admin,node_enroll,node_read,node_write,assignment_read,assignment_write,media_read,media_write,release_read,release_write");
  const api = (path, ...args) => request(`${controlUrl}/api/v1/${path}`, admin, ...args);
  const clips = await Promise.all([320, 480].map(width => publish(api, dir, width)));
  const uploaded = [320, 480].reduce((sum, width) => sum + statSync(join(dir, `test-${width}.mp4`)).size, 0);
  const cableEnv = { ...env, CUELIGHT_URL: controlUrl, CUELIGHT_TOKEN: issue("media_read,media_write"), CUELIGHT_CA_FILE: ca,
    CABLE_DB_PATH: join(dir, "cable.db"), PORT: String(cablePort), HOST: host, CABLE_PUBLIC_URL: origin };
  const startCable = () => service(cleanup, process.execPath, ["src/server/main.ts"], cableEnv, cable);
  const stop = startCable();
  await ready(`${origin}/`);
  const post = (path, data) => request(`${origin}/api/${path}`, null, data);
  const deployment = await post("deployments", { name: "Test", timezone: "UTC" });
  const base = `deployments/${deployment.id}`;
  const channel = await post(`${base}/channels`, { number: 8, name: "Offline playback" });
  const segments = clips.map(clip => ({ mediaId: clip.id, durationSeconds: 6 }));
  await post(`channels/${channel.id}/blocks`, { title: "Two sizes", startsAt: new Date(Date.now() - 2000), endsAt: new Date(Date.now() + 240000), segments: Array(20).fill(segments).flat() });
  const game = await api("media", { kind: "web", title: "The Bell Below", url: `${origin}/bell-below/#cable-sandbox=play/` });
  const gameChannel = await post(`${base}/channels`, { number: 9, name: "Game" });
  await post(`channels/${gameChannel.id}/blocks`, { title: game.title, startsAt: new Date(Date.now() - 2000),
    endsAt: new Date(Date.now() + 240000), mediaId: game.id });
  const { media } = await post(`${base}/cuelight-media`);
  const grant = await api("app-assets/grants", { appMediaId: media.id, appOrigin: origin, deploymentId: deployment.id, mediaIds: clips.map(c => c.id) });
  await stop();
  cableEnv.CABLE_APP_ASSETS = JSON.stringify([{ deploymentId: deployment.id, token: grant.token }]);
  startCable();
  await ready(`${origin}/`);
  const profile = join(dir, "profile"), network = join(profile, "networks/kiosk");
  const { secret } = await api("enrollment-tokens");
  const provision = spawn(player, ["provision", "--token-stdin", "--node-name", "Test", "--control-url", controlUrl,
    "--ca-file", ca, "--output", join(network, "identity")], { env, timeout: 10000 });
  provision.stdin.end(secret);
  const [code] = await once(provision, "exit");
  assert.equal(code, 0, "player enrollment");
  const { nodeId } = JSON.parse(readFileSync(join(network, "identity/node.json")));
  writeFileSync(join(profile, "settings.json"), JSON.stringify({ networks: [{ id: "kiosk", name: "Test", controlUrl, enabled: true }] }));
  const debug = await port();
  service(cleanup, join(desktop, "node_modules/electron/dist/electron"), [".", `--remote-debugging-port=${debug}`],
    { ...env, CUELIGHT_LINUX_KIOSK: "1", CUELIGHT_PLAYER_BINARY: player, CUELIGHT_PLAYER_POLL_WAIT: "1s" }, desktop);
  const endpoint = `http://${host}:${debug}`;
  await ready(`${endpoint}/json/version`);
  const browser = await chromium.connectOverCDP(endpoint);
  cleanup.defer(() => browser.close());
  await until("player registration", async () => (await fetch(`${controlUrl}/api/v1/nodes/${nodeId}/status`, { headers: { Authorization: `Bearer ${admin}` } })).ok);
  await api(`nodes/${nodeId}/assignment`, { mediaId: media.id, deliveryMode: "stream", expectedGeneration: 0 }, "PUT", { "If-Match": '"generation:0"' });
  const page = await until("guide launch", () => browser.contexts().flatMap(c => c.pages()).find(p => p.url().startsWith(`${origin}/guide/`)));
  await page.getByText("Offline playback", { exact: true }).first().waitFor({ timeout: 10000 });
  await page.keyboard.press("Enter");
  const localWidth = () => page.evaluate(() => {
    const video = document.querySelector("video");
    return video?.currentSrc.startsWith("cuelight-asset:") && !video.paused && video.readyState >= 2 && video.currentTime > 0.25 ? video.videoWidth : 0;
  });
  const capture = async name => {
    if (process.env.CUELIGHT_PROOF_DIR) await page.screenshot({ path: join(process.env.CUELIGHT_PROOF_DIR, `${name}.png`) });
  };
  const before = await until("local playback", localWidth, 30000);
  guide.enable(false);
  server.enable(false);
  await capture("isolated");
  const after = await until("next local item in outage", async () => {
    const width = await localWidth();
    return width && width !== before && width;
  });
  assert.deepEqual([before, after].sort(), [320, 480]);
  t.diagnostic(`No network: ${before}px → ${after}px via native player`);
  await capture("next");
  server.enable(true);
  guide.enable(true);
  await api(`app-assets/grants/${grant.id}`, undefined, "DELETE");
  await until("revocation and network fallback", () => page.evaluate(() => {
    const video = document.querySelector("video");
    return video?.currentSrc.startsWith(location.origin + "/") && !video.paused && video.readyState >= 2 && video.currentTime > 0.25;
  }), 30000);
  t.diagnostic("Restored online streaming after revocation");

  // Serve the original game under the guide's origin, like a static proxy.
  // Leave the wrapper unavailable: the isolated desktop must go to /play/.
  const dirGame = resolve(desktop, "../../games/dungeon");
  const gamePattern = `${origin}/bell-below/play/**`;
  await page.route(gamePattern, route => {
    const name = new URL(route.request().url()).pathname.slice("/bell-below/play/".length);
    if (!["", "game.js", "art.js", "style.css", "sdk/controlset.js"].includes(name)) return route.fulfill({ status: 404 });
    return route.fulfill({ path: join(dirGame, name || "index.html"), headers: { "Access-Control-Allow-Origin": "*" } });
  });
  const controls = page.waitForRequest(request => request.url().endsWith("/remote/controls") &&
    request.postDataJSON().controls?.title === "The Bell Below", { timeout: 10000 });
  await page.keyboard.press("PageUp");
  await controls;
  const frame = page.frame({ url: `${origin}/bell-below/play/` });
  assert.ok(frame);
  assert.equal(await page.evaluate(() => typeof window.cuelightAssets?.resolveAsset), "function");
  assert.equal(await frame.evaluate(() => {
    if (window.origin !== "null" || window.cuelightAssets) return false;
    try { return typeof parent.cuelightAssets === "undefined"; }
    catch (error) { return error.name === "SecurityError"; }
  }), true);
  await page.keyboard.press("Enter");
  await frame.getByRole("heading", { name: "Moth market" }).waitFor({ timeout: 3000 });
  t.diagnostic("Bell Below: isolated game accepted guide input and could not read parent.cuelightAssets");
  await capture("game");

  await page.unroute(gamePattern);
  guide.enable(false);
  await page.locator('[data-runtime-state="player-failure"] .cable-station-slate').waitFor({ timeout: 20000 });
  assert.equal(await page.locator("iframe").count(), 0);
  t.diagnostic("Lost web origin: local slate, no stale frame");
  await capture("slate");
  guide.enable(true);

  const counters = await until("cache telemetry", async () => {
    const { items } = await api(`nodes/${nodeId}/events`, undefined, "GET");
    return items.findLast(e => e.type === "app_assets_cache" && e.data.bytesServed > 0)?.data;
  });
  assert.equal(counters.bytesFetched, uploaded);
  assert.ok(counters.hits >= 2);
  t.diagnostic(`CAS: ${uploaded} bytes uploaded, ${counters.bytesFetched} fetched, ${counters.bytesServed} served, ${counters.hits} hits`);
});
