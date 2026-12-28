// Linux, Node 24. Run explicitly with xvfb-run -a node --test <this file>.
// Requires Docker (postgres:17-alpine), ffmpeg, built desktop + sidecars,
// bin/cuelight-control and a built sibling cuelight-cable (or CABLE_CHECKOUT).
// Set CUELIGHT_LEGACY_PLAYER to an older cache-only player for the downgrade case.
// CUELIGHT_MEASURE_FLIPS=1 samples 20 cold and warm inputs. Run the rendition
// case at both 1280x720 and 1920x1080 using Xvfb's -screen option.
// All credentials, media and clocks belong to a new disposable stack.
import assert from "node:assert/strict";
import { execFileSync, spawn } from "node:child_process";
import { createHash, randomBytes, randomUUID } from "node:crypto";
import { once } from "node:events";
import { closeSync, existsSync, mkdirSync, mkdtempSync, openSync, readFileSync, rmSync, statSync, writeFileSync, writeSync } from "node:fs";
import { connect, createServer } from "node:net";
import { tmpdir } from "node:os";
import { dirname, join, resolve } from "node:path";
import { Transform } from "node:stream";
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
async function gate(cleanup, target, tail) {
  const sockets = new Set();
  let online = true, unavailable = false, hold;
  const server = createServer(client => {
    if (unavailable) {
      client.on("error", () => client.destroy());
      client.once("data", () => client.end("HTTP/1.1 503 Service Unavailable\r\nConnection: close\r\nContent-Length: 0\r\n\r\n"));
      return;
    }
    if (!online) return client.destroy();
    const upstream = connect(target, host);
    for (const socket of [client, upstream]) {
      sockets.add(socket);
      socket.on("error", () => socket.destroy());
      socket.on("close", () => { sockets.delete(socket); client.destroy(); upstream.destroy(); });
    }
    // Withhold the tail of the first large response without terminating TLS.
    // Only the cold-tune fixture enables this; its sole large file is the film.
    let received = 0;
    const response = tail ? upstream.pipe(new Transform({
      transform(chunk, _, done) {
        received += chunk.length;
        if (received < tail.after || tail.held) return done(null, chunk);
        tail.held = true;
        tail.release.promise.then(() => done(null, chunk));
      },
    })) : upstream;
    response.pipe(client);
    // Stop the first request before the upstream sees any bytes. An open
    // socket with no request yet (Chromium preconnect) doesn't count.
    if (!hold) client.pipe(upstream);
    else client.once("readable", async () => {
      if (hold && client.readableLength) {
        const pending = hold;
        hold = undefined;
        pending.socket = client;
        await pending.release.promise;
      }
      if (!client.destroyed) client.pipe(upstream);
    });
  }).listen(0, host);
  await once(server, "listening");
  function enable(value, http503 = false) {
    online = value;
    unavailable = http503;
    if (!online) for (const socket of sockets) socket.destroy();
  }
  cleanup.defer(() => { enable(false); server.close(); });
  function holdNext() {
    enable(false);
    enable(true);
    hold = { release: Promise.withResolvers() };
    return hold;
  }
  return { port: server.address().port, enable, holdNext };
}

function service(cleanup, command, args, env, cwd) {
  const child = spawn(command, args, { env, cwd, stdio: "ignore", detached: cwd === desktop });
  // The actual kiosk is supervised as a service. Reap the fixture's whole
  // process group too if a regression takes down Electron but not its player.
  if (cwd === desktop) child.once("exit", () => {
    try { process.kill(-child.pid, "SIGTERM"); }
    catch (error) { if (error.code !== "ESRCH") throw error; }
  });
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

const sha256 = bytes => createHash("sha256").update(bytes).digest("hex");

async function publish(api, dir, width, duration = 6, height = 180, fastStart = true) {
  const name = `test-${width}.mp4`, file = join(dir, name);
  const long = duration > 6;
  const fps = long ? 2 : 24;
  // Keep cache-pressure fixtures eligible for original reuse. The full-HD
  // source deliberately needs ingest to move the index before its frames.
  execFileSync("ffmpeg", ["-v", "error", "-f", "lavfi", "-i", `testsrc2=size=${width}x${height}:rate=${fps}:duration=${duration}`,
    "-c:v", "libx264", "-threads", "2", "-g", String(fps * 2), ...(long ? ["-preset", "veryfast", "-crf", "40"] : []),
    ...(fastStart ? ["-movflags", "+faststart"] : ["-preset", "ultrafast"]), file]);
  return uploadMedia(api, name, readFileSync(file), "video/mp4");
}

async function uploadMedia(api, name, bytes, mediaType) {
  const upload = await api("uploads", { name, length: bytes.length, mediaType });
  for (let offset = 0; offset < bytes.length; offset += 512 * 1024) {
    await api(`uploads/${upload.id}`, bytes.subarray(offset, offset + 512 * 1024), "PATCH",
      { "Content-Type": "application/offset+octet-stream", "Upload-Offset": String(offset) });
  }
  const asset = await api(`uploads/${upload.id}/complete`);
  const { id } = await api("media", { assetId: asset.id, title: name, tags: [], playback: { fit: "fit", loop: true, muted: true, volume: 0, orientation: 0 } });
  return { id, digest: sha256(bytes), size: bytes.length };
}

async function proveLongPlayback(page, long, startsAt) {
  // Exercise the same missing-handle response as expiry, without sleeping
  // five minutes: fill the real per-document handle table while offline.
  // Seek while the original handle still authorizes decoder range reads.
  // Only invalidate it after playback has reached the lagging position.
  const previous = await page.evaluate(() => {
    const video = document.querySelector("video");
    video.pause();
    video.currentTime -= 8;
    return video.currentTime;
  });
  await page.waitForFunction(previous => {
    const video = document.querySelector("video");
    return video?.paused && !video.seeking && Math.abs(video.currentTime - previous) < 0.5;
  }, previous, { timeout: 4000 });
  await page.evaluate(async ({ id, digest }) => {
    const video = document.querySelector("video");
    // Reusing the element's buffered URL can replay decoded data without
    // touching the scheme handler. Reserve a second handle for the same file
    // and let it expire unused. Only the guide can replace it after failure.
    const old = await window.cuelightAssets.resolveAsset(id, digest);
    if (!old) throw Error("Missing local file");
    for (let i = 0; i < 256; i++) {
      if (!await window.cuelightAssets.resolveAsset(id, digest)) throw Error("Lost access to cached programme");
    }
    const denied = await fetch(old, { method: "HEAD" }).then(r => !r.ok, () => true);
    if (!denied) throw Error("Old handle remained live");
    video.src = old;
  }, long);
  assert.ok(previous > 300);
  const position = await until("new local handle after five minutes", () => page.evaluate(previous => {
    const video = document.querySelector("video");
    return video?.currentSrc.startsWith("cuelight-asset:") && !video.paused && video.readyState >= 2 &&
      video.currentTime > previous && video.currentTime;
  }, previous));
  const live = (Date.now() - startsAt) / 1000;
  assert.ok(Math.abs(position - live) < 1.5, `Rejoined ${position}s, expected ${live}s live (stalled at ${previous}s)`);
  return position;
}

async function crashRenderer(page) {
  const target = await page.context().newCDPSession(page);
  const crashed = page.waitForEvent("crash", { timeout: 3000 });
  await Promise.race([target.send("Page.crash"), crashed]);
  await crashed;
}

async function proveAppRecovery(t, browser, origin, guide, assign, events, fallback, media) {
  const pages = () => browser.contexts().flatMap(context => context.pages());
  const attempts = new Set();
  const releases = async () => {
    assert.ok(browser.isConnected(), "kiosk exited instead of recovering the app");
    const items = await events();
    for (const event of items) {
      if (!event.type.startsWith("release_") || attempts.has(event.id)) continue;
      t.diagnostic(`Generation ${event.data.generation}: ${event.type} ${event.data.operation ?? ""}`);
      attempts.add(event.id);
    }
    return items;
  };
  const app = previous => until("guide launch", async () => {
    await releases();
    return pages().find(page => page !== previous && page.url().startsWith(`${origin}/guide/`));
  }, 25000);
  await assign({ mediaId: fallback.id }, "cache_then_play", 0);
  await until("committed fallback", async () => (await events()).some(e => e.type === "release_healthy" && e.data.generation === 1));
  const direct = pages().find(page => /^http:\/\/127\.0\.0\.1:\d+\/$/.test(page.url()));
  assert.ok(direct, "missing local file view");
  const video = await direct.locator("video").elementHandle({ timeout: 2000 });
  const playhead = () => video.evaluate(v => v.isConnected && !v.paused && v.currentTime);
  const before = await playhead();
  assert.ok(before > 0);
  guide.enable(false, true);
  await assign({ mediaId: media.id }, "stream", 1);
  await until("two failed launches", async () =>
    (await events()).filter(e => e.type === "release_failed" && e.data.operation === "start renderer").length >= 2);
  const after = await playhead();
  assert.ok(after > before, "same fallback video should still be playing");
  t.diagnostic(`Two guide 503s: original fallback advanced from ${before.toFixed(1)}s to ${after.toFixed(1)}s`);
  if (process.env.CUELIGHT_PROOF_DIR) await direct.screenshot({ path: join(process.env.CUELIGHT_PROOF_DIR, "fallback.png") });

  guide.enable(true);
  const first = await app();
  // Crash the isolated renderer after handoff but before probation ends.
  await first.waitForLoadState("load");
  await until("fallback retired", () => direct.isClosed());
  await first.waitForFunction(() => window.cuelightAssets && performance.now() > 900, null, { timeout: 2000 });
  await crashRenderer(first);
  await until("failed probation", async () =>
    (await releases()).some(event => event.type === "release_failed" && event.data.operation === "verify probation"));
  const restored = await until("direct fallback restored", () => pages().find(page => /^http:\/\/127\.0\.0\.1:\d+\/$/.test(page.url())));
  await restored.waitForFunction(() => document.querySelector("video")?.currentTime > 0.15, null, { timeout: 3000 });
  const recovered = await app(first);
  await recovered.getByText("Offline playback", { exact: true }).first().waitFor({ timeout: 10000 });
  await until("healthy replacement", async () => (await releases()).some(e => e.type === "release_healthy" && e.data.generation === 2));
  t.diagnostic("Renderer crashed in probation; restored direct video, recovered and committed without another assignment");
  return recovered;
}

test("A changing playlist cannot supersede the pending guide at a slot boundary", async t => {
  const { browser, guide, api, assign, events, clips, media } = await fixture(t);
  const durationSeconds = 2;
  const items = Array.from({ length: 24 }, (_, i) => ({
    mediaId: clips[i % clips.length].id, position: i + 1, durationSeconds,
  }));
  const playlist = await api("playlists", { name: "Alternating widths", items });
  const pages = () => browser.contexts().flatMap(c => c.pages());
  const active = () => pages().find(p => /^http:\/\/127\.0\.0\.1:\d+\/items\//.test(p.url()));
  const healthy = async generation => (await events()).some(e => e.type === "release_healthy" && e.data.generation === generation);
  await assign({ playlistId: playlist.id }, "cache_then_play", 0);
  await until("committed playlist", () => healthy(1));
  const playingWidth = async () => {
    const page = active();
    if (!page) return 0;
    try {
      return await page.evaluate(() => {
        const video = document.querySelector("video");
        return video && !video.paused && video.currentTime > 0 && video.videoWidth;
      });
    } catch (error) {
      if (page.isClosed() || /Execution context was destroyed/.test(error.message)) return 0;
      throw error;
    }
  };
  const pending = guide.holdNext();
  await assign({ mediaId: media.id }, "stream", 1);
  try {
    const socket = await until("guide request started", () => pending.socket);
    const started = performance.now();
    const first = await until("playing playlist item during guide load", playingWidth);
    const next = await until("playlist switched sizes while guide still pending", async () => {
      const width = await playingWidth();
      return width !== first && width;
    }, 5000);
    assert.deepEqual([first, next].sort(), [320, 480]);
    if (process.env.CUELIGHT_PROOF_DIR) await active().screenshot({ path: join(process.env.CUELIGHT_PROOF_DIR, "playlist.png") });
    // Even when staging starts just before a cut, hold it longer than a
    // complete slot so an accidental retry cannot beat the next boundary.
    const remaining = durationSeconds * 1000 + 600 - (performance.now() - started);
    if (remaining > 0) await delay(remaining);
    assert.ok(!socket.destroyed, "a playlist transition cancelled the pending app request");
    t.diagnostic(`Playlist ${first}px → ${next}px during a ${((performance.now() - started) / 1000).toFixed(1)}s guide load; slots ${durationSeconds}s`);
  } finally {
    pending.release.resolve();
  }
  await until("app committed after playlist boundary", () => healthy(2));
  assert.equal(active(), undefined);
  const failures = (await events()).filter(e => e.type === "release_failed" && e.data.generation === 2);
  assert.deepEqual(failures.map(e => e.data.operation), [], "guide must commit on first attempt");
  t.diagnostic("Guide committed on the first attempt; no playlist frame remained");
});

async function fixture(t, { binary = player, single = false, tail, prepare, live = !single, cacheBytes, streaming = false, managed = false } = {}) {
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
  const serverPort = await port(), server = await gate(cleanup, serverPort, tail), controlUrl = `https://${host}:${server.port}`;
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
  const ready = url => until(url, () => fetch(url, { signal: AbortSignal.timeout(1000) }).then(r => r.ok, () => false));
  const startControl = async () => {
    const stop = service(cleanup, control, ["serve"], controlEnv);
    await ready(`${controlUrl}/health`);
    return stop;
  };
  const stopControl = await startControl();
  const issue = scopes => JSON.parse(execFileSync(control, ["admin", "token", "create", "--scopes", scopes], { env: controlEnv })).secret;
  const admin = issue("security_admin,node_enroll,node_read,node_write,assignment_read,assignment_write,media_read,media_write,release_read,release_write");
  const api = (path, ...args) => request(`${controlUrl}/api/v1/${path}`, admin, ...args);
  const clips = single ? [] : await Promise.all([320, 480].map(width => publish(api, dir, width)));
  const duration = streaming ? 180 : single && live ? 1800 : 660;
  const long = prepare ? undefined : await publish(api, dir, 512, duration);
  const fallback = single ? undefined : await publish(api, dir, 384, 60);
  const uploaded = clips.reduce((sum, clip) => sum + clip.size, 0);
  if (long) assert.ok(long.size > uploaded); // Budget holds either this programme or both short cuts.
  // The old document may still be streaming as the saved station loads.
  // Keep that traffic off the socket gate reserved for the native player.
  const relay = managed && tail ? await gate(cleanup, serverPort) : undefined;
  const cableEnv = { ...env, CUELIGHT_URL: relay ? `https://${host}:${relay.port}` : controlUrl, CUELIGHT_TOKEN: issue("media_read,media_write"), CUELIGHT_CA_FILE: ca,
    CABLE_DB_PATH: join(dir, "cable.db"), PORT: String(cablePort), HOST: host, CABLE_PUBLIC_URL: origin };
  const startCable = () => service(cleanup, process.execPath, ["src/server/main.ts"], cableEnv, cable);
  const stop = startCable();
  await ready(`${origin}/`);
  const post = (path, data) => request(`${origin}/api/${path}`, null, data);
  const deployment = await post("deployments", { name: "Test", timezone: "UTC" });
  const base = `deployments/${deployment.id}`;
  if (!single) {
    const channel = await post(`${base}/channels`, { number: 8, name: "Offline playback" });
    const segments = clips.map(clip => ({ mediaId: clip.id, durationSeconds: 6 }));
    await post(`channels/${channel.id}/blocks`, { title: "Two sizes", startsAt: new Date(Date.now() - 2000), endsAt: new Date(Date.now() + 240000), segments: Array(20).fill(segments).flat() });
    const game = await api("media", { kind: "web", title: "The Bell Below", url: `${origin}/bell-below/#cable-sandbox=play/` });
    const gameChannel = await post(`${base}/channels`, { number: 10, name: "Game" });
    await post(`channels/${gameChannel.id}/blocks`, { title: game.title, startsAt: new Date(Date.now() - 2000),
      endsAt: new Date(Date.now() + 240000), mediaId: game.id });
  }
  const startsAt = Date.now() - (streaming ? 2000 : single && live ? 1200000 : 301000);
  if (long) {
    const feature = await post(`${base}/channels`, { number: 9, name: "Long playback" });
    await post(`channels/${feature.id}/blocks`, { title: `${duration / 60} minutes`, startsAt: new Date(startsAt),
      endsAt: new Date(startsAt + duration * 1000), mediaId: long.id, seekPolicy: live ? "live" : "restart" });
  }
  const files = prepare ? await prepare({ api, dir, post, base, origin }) : [...clips, long];
  const { media } = await post(`${base}/cuelight-media`);
  let grant;
  if (!streaming) {
    grant = await api("app-assets/grants", { appMediaId: media.id, appOrigin: origin, deploymentId: deployment.id,
      ...(managed ? { readyFiles: true } : { mediaIds: files.map(c => c.id) }) });
    await stop();
    cableEnv.CABLE_APP_ASSETS = JSON.stringify([{ deploymentId: deployment.id, token: grant.token }]);
    startCable();
    await ready(`${origin}/`);
  }
  const profile = join(dir, "profile"), network = join(profile, "networks/kiosk");
  const { secret } = await api("enrollment-tokens");
  const provision = spawn(binary, ["provision", "--token-stdin", "--node-name", "Test", "--control-url", controlUrl,
    "--ca-file", ca, "--output", join(network, "identity")], { env, timeout: 10000 });
  provision.stdin.end(secret);
  const [code] = await once(provision, "exit");
  assert.equal(code, 0, "player enrollment");
  const { nodeId } = JSON.parse(readFileSync(join(network, "identity/node.json")));
  writeFileSync(join(profile, "settings.json"), JSON.stringify({ networks: [{ id: "kiosk", name: "Test", controlUrl, enabled: true }] }));
  const cas = ({ digest }) => join(network, "state/cas/sha256", digest.slice(0, 2), digest);
  const intact = clip => existsSync(cas(clip)) && sha256(readFileSync(cas(clip))) === clip.digest;
  const debug = await port();
  service(cleanup, join(desktop, "node_modules/electron/dist/electron"), [".", `--remote-debugging-port=${debug}`],
    { ...env, CUELIGHT_LINUX_KIOSK: "1", CUELIGHT_PLAYER_BINARY: binary, CUELIGHT_PLAYER_POLL_WAIT: "1s",
      CUELIGHT_PLAYER_CACHE_MAX_BYTES: String(cacheBytes ?? 4 * (long?.size ?? 32 * 1024 * 1024)) }, desktop);
  const endpoint = `http://${host}:${debug}`;
  await ready(`${endpoint}/json/version`);
  const browser = await chromium.connectOverCDP(endpoint);
  cleanup.defer(() => browser.close());
  await until("player registration", async () => (await fetch(`${controlUrl}/api/v1/nodes/${nodeId}/status`, { headers: { Authorization: `Bearer ${admin}` } })).ok);
  const events = async () => (await api(`nodes/${nodeId}/events?limit=100`, undefined, "GET")).items;
  const assign = (target, deliveryMode, expectedGeneration) => api(`nodes/${nodeId}/assignment`,
    { ...target, deliveryMode, expectedGeneration }, "PUT", { "If-Match": `"generation:${expectedGeneration}"` });
  return { browser, guide, api, assign, events, clips, media, origin, server, relay, grant, long, startsAt, cas, intact, uploaded, fallback, files, startControl, stopControl, nodeId };
}

test("Managed rotation streams while surfing, caches once, and reopens locally", async t => {
  const { browser, assign, media, origin, files, intact, api, nodeId, events, grant } = await fixture(t, {
    single: true, managed: true, async prepare({ api, dir, post, base, origin }) {
      const files = [];
      for (const width of [320, 480]) {
        const clip = await publish(api, dir, width, 6);
        const channel = await post(`${base}/channels`, { number: 86 + files.length, name: `Reel ${width}` });
        await request(`${origin}/api/channels/${channel.id}/lineup`, null, { mediaId: clip.id }, "POST", { "If-Match": `"v${channel.version}"` });
        const ready = await until("playable rendition", async () => (await api(`media/${clip.id}`, undefined, "GET")).renditions?.[0], 30000);
        files.push({ ...clip, digest: ready.digest, size: ready.size });
      }
      return files;
    },
  });
  const open = async (generation, previous) => {
    await assign({ mediaId: media.id }, "stream", generation);
    return until("managed guide", async () => {
      const page = browser.contexts().flatMap(c => c.pages()).find(p => p !== previous && p.url().startsWith(`${origin}/guide/`));
      return page && await page.evaluate(() => window.cuelightAssets?.managed).catch(() => false) && page;
    });
  };
  const playing = (page, width, local) => page.waitForFunction(({ width, local }) => {
    const v = document.querySelector("video");
    return v?.videoWidth === width && v.currentTime > 0.05 && !v.paused && v.currentSrc.startsWith("cuelight-asset:") === local;
  }, { width, local }, { timeout: 32000 });
  const page = await open(0);
  await page.locator('[data-runtime-state="ready"]').waitFor();
  const nominations = [];
  page.on("request", req => {
    if (req.url().endsWith("/assets") && req.method() === "POST" && req.postDataJSON().channelId) nominations.push(req.postDataJSON());
  });
  await page.keyboard.press("Enter");
  await playing(page, 320, false);
  await page.keyboard.press("PageUp");
  await playing(page, 480, false);
  assert.deepEqual(nominations, []);
  await playing(page, 480, true);
  await until("verified local reel", () => intact(files[1]));
  assert.equal(intact(files[0]), false);
  assert.equal(nominations[0]?.streaming?.[0], files[1].digest);
  const cached = await until("first fetch", async () => (await events()).find(e => e.type === "app_assets_cache" && e.data.bytesFetched > 0)?.data);
  assert.equal(cached.bytesFetched, files[1].size);
  const local = await page.locator("video").elementHandle();
  await local.evaluate(video => new Promise((resolve, reject) => {
    let wraps = 0;
    const timer = setTimeout(() => reject(new Error("Did not see two local wraps")), 16000);
    const seek = () => {
      if (video.currentTime < 1 && ++wraps === 2) {
        clearTimeout(timer);
        video.removeEventListener("seeked", seek);
        resolve();
      }
    };
    video.addEventListener("seeked", seek);
  }));
  assert.ok(await local.evaluate(v => v.isConnected && !v.paused));
  const policy = await api(`nodes/${nodeId}/cache`, undefined, "GET");
  assert.equal(policy.supported, true);
  assert.ok(policy.policy.enabled);
  const next = await open(1, page);
  await playing(next, 480, true);
  const totals = await until("local reads", async () => (await events()).find(e => e.type === "app_assets_cache" &&
    e.data.bytesServed > cached.bytesServed)?.data);
  assert.equal(totals.bytesFetched, files[1].size);
  await api(`app-assets/grants/${grant.id}`, undefined, "DELETE");
  await until("withdrawn handle", () => next.evaluate(async file => !await window.cuelightAssets.resolveAsset(file.id, file.digest), files[1]), 30000);
  t.diagnostic(`One ${files[1].size} byte transfer, ${totals.bytesServed} bytes served, revocation effective`);
});

test("A cold tune retries after both servers become reachable", { skip: !process.env.CUELIGHT_RECOVERY }, async t => {
  const { browser, assign, media, origin, files, intact, server, guide } = await fixture(t, {
    single: true, managed: true, async prepare({ api, dir, post, base, origin }) {
      const file = await publish(api, dir, 480, 18);
      const channel = await post(`${base}/channels`, { number: 16, name: "Film" });
      await request(`${origin}/api/channels/${channel.id}/lineup`, null, { mediaId: file.id }, "POST", { "If-Match": `"v${channel.version}"` });
      return [file];
    },
  });
  await assign({ mediaId: media.id }, "stream", 0);
  const page = await until("guide", () => browser.contexts().flatMap(c => c.pages()).find(p => p.url().startsWith(`${origin}/guide/`)));
  await page.locator('[data-runtime-state="ready"]').waitFor();
  await page.keyboard.press("Enter");
  await page.waitForFunction(() => document.querySelector("video")?.currentTime > 0);
  guide.enable(false);
  server.enable(false);
  await delay(30000);
  const report = page.waitForResponse(r => r.request().method() === "POST" && r.url().endsWith("/signals:exchange") &&
    r.request().postDataJSON().state?.state === "playing" && r.ok(), { timeout: 40000 });
  server.enable(true);
  guide.enable(true);
  await report;
  await until("cold nomination retry", () => intact(files[0]), 60000);
});

// Explicit long outage trial. The gateways sever control and guide sockets
// only. The OS stays online and the test never dispatches a reconnect event.
for (const fault of ["after verification", "during download", "stalled cache with saving switched off"]) {
  test(`Managed sparse recovery: ${fault}`, { skip: !process.env.CUELIGHT_RECOVERY }, t => recoverManaged(t, fault));
}

async function recoverManaged(t, fault) {
  const during = fault === "during download";
  let source;
  const tail = { after: Infinity, held: false, release: Promise.withResolvers() };
  t.after(() => tail.release.resolve());
  const { browser, assign, media, origin, files, cas, intact, server, relay, guide, api, nodeId } = await fixture(t, {
    single: true, managed: true, tail, cacheBytes: 512 << 20, async prepare({ api, dir, post, base }) {
      const block = join(dir, "block.mp4"), reel = join(dir, "reel.mp4");
      execFileSync("ffmpeg", ["-v", "error", "-f", "lavfi", "-i", "testsrc2=size=640x360:rate=24:duration=6",
        "-c:v", "libx264", "-threads", "2", "-g", "48", "-b:v", "1500k", "-minrate", "1500k", "-maxrate", "1500k",
        "-bufsize", "1500k", "-x264-params", "nal-hrd=cbr", block]);
      // The interrupted case must reach a natural wrap within this trial.
      execFileSync("ffmpeg", ["-v", "error", "-stream_loop", during ? "4" : "199", "-i", block, "-c", "copy", "-movflags", "+faststart", reel]);
      source = readFileSync(reel);
      const clip = await uploadMedia(api, "reel.mp4", source, "video/mp4");
      const bed = join(dir, "silence.mp3");
      execFileSync("ffmpeg", ["-v", "error", "-f", "lavfi", "-i", "anullsrc=r=44100:cl=mono", "-t", "60", "-b:a", "96k", bed]);
      const audio = await uploadMedia(api, "silence.mp3", readFileSync(bed), "audio/mpeg");
      const channel = await post(`${base}/channels`, { number: 86, name: "Film",
        audioBed: { level: 1, policy: "mix", tracks: [{ mediaId: audio.id, durationSeconds: 60 }] } });
      const startsAt = Date.now() - 1000;
      await post(`channels/${channel.id}/blocks`, { title: "Reel", startsAt: new Date(startsAt),
        endsAt: new Date(startsAt + 1200000), seekPolicy: "restart",
        ...(during ? { segments: Array(40).fill({ mediaId: clip.id, durationSeconds: 30 }) } : { mediaId: clip.id }) });
      const ready = await until("eligible source", async () => (await api(`media/${clip.id}`, undefined, "GET")).renditions?.[0], 30000);
      assert.equal(ready.digest, clip.digest);
      return [clip, audio];
    },
  });
  const [film, audio] = files;
  const total = film.size + audio.size;
  const tmp = resolve(dirname(cas(film)), "../../.tmp");
  const prefix = Math.floor(source.length / 2);
  // Save a station via the guide. Only the next session is the playback
  // under test: a saved tune, not the manual surfing grace period.
  await assign({ mediaId: media.id }, "stream", 0);
  const app = previous => browser.contexts().flatMap(c => c.pages()).find(p => p !== previous && p.url().startsWith(`${origin}/guide/`));
  const first = await until("guide", () => app());
  await first.locator('[data-runtime-state="ready"]').waitFor();
  const saved = first.waitForResponse(r => r.ok() && r.request().method() === "PUT" && r.url().endsWith("/screen/resume"));
  await first.keyboard.press("Enter");
  await saved;
  await first.waitForFunction(() => document.querySelector("video")?.currentTime > 0);
  assert.equal(intact(film), false);
  const seek = join(tmp, `seek-${film.digest}-${prefix}`);
  mkdirSync(tmp, { recursive: true });
  writeFileSync(join(tmp, `prefetch-${audio.digest}`), Buffer.alloc(Math.floor(audio.size / 2), 0xa5), { flag: "wx" });
  const fd = openSync(seek, "wx", 0o600);
  try {
    writeSync(fd, source, 0, prefix, 0);
    writeSync(fd, Buffer.alloc(65536, 0xa5), 0, 65536, source.length - 65536);
  } finally { closeSync(fd); }
  assert.ok(statSync(seek).blocks * 512 < source.length * 0.6);
  // Count from before the new document loads. A zero HTTP request count
  // rules out browser bytes even for cancelled, partial or failed responses.
  const httpMedia = request => {
    const url = new URL(request.url());
    return /^https?:$/.test(url.protocol) && (request.resourceType() === "media" || files.some(f => url.pathname.endsWith(`/media/${f.id}/content`)));
  };
  let browserRequests = 0, browserTransfers = 0;
  for (const context of browser.contexts()) {
    context.on("request", request => { if (httpMedia(request)) browserRequests++; });
    context.on("response", response => {
      if (response.ok() && httpMedia(response.request())) {
        browserTransfers++;
        t.diagnostic(`Browser media: ${response.status()} ${response.headers()["content-range"] ?? response.headers()["content-length"]}`);
      }
    });
  }
  tail.after = (during ? 1 : 4) << 20;
  const tuned = performance.now();
  await assign({ mediaId: media.id }, "stream", 1);
  const page = await until("saved guide", () => app(first));
  const reports = [];
  page.on("response", response => {
    if (response.request().method() === "POST" && response.url().endsWith("/signals:exchange")) {
      reports.push(response.ok() ? response.request().postDataJSON().state?.state : response.status());
    }
  });
  const frame = width => page.evaluate(width => new Promise((resolve, reject) => {
    const timeout = setTimeout(() => {
      const v = document.querySelector("video");
      reject(new Error(`No ${width}px frame; state=${document.querySelector("[data-runtime-state]")?.dataset.runtimeState}, width=${v?.videoWidth}, ready=${v?.readyState}, paused=${v?.paused}, error=${v?.error?.code}`));
    }, 30000);
    const find = () => {
      const v = document.querySelector("video");
      if (!v || v.videoWidth !== width || v.paused) return requestAnimationFrame(find);
      v.requestVideoFrameCallback((_, meta) => {
        clearTimeout(timeout);
        resolve({ at: meta.mediaTime, local: v.currentSrc.startsWith("cuelight-asset:") });
      });
    };
    find();
  }), width);
  const interrupt = async (ms, width) => {
    guide.enable(false);
    server.enable(false);
    relay.enable(false);
    tail.release.resolve();
    await delay(ms);
    reports.length = 0;
    const restored = performance.now();
    server.enable(true);
    relay.enable(true);
    guide.enable(true);
    const after = await frame(width);
    t.diagnostic(`${ms}ms outage: first observed ${width}px frame after restoration ${Math.round(performance.now()-restored)}ms, local=${after.local}`);
    await until("resumed reports", () => reports.includes("playing"), 40000)
      .finally(() => t.diagnostic(`Exchange responses: ${reports.join(", ")}`));
  };
  assert.equal((await frame(640)).local, true);
  t.diagnostic(`First frame ${Math.round(performance.now()-tuned)}ms from reassignment, half of ${source.length} bytes previously on disk`);
  assert.ok(tail.held && !intact(film));
  assert.equal(browserRequests, 0);
  assert.ok(!existsSync(seek));
  if (fault === "stalled cache with saving switched off") {
    // The gateway still holds the cache response. A live policy change
    // must release the writer and continue the decoder over the network.
    const cache = `nodes/${nodeId}/cache`;
    const partial = join(tmp, `prefetch-${film.digest}`);
    const prefixBytes = statSync(partial).size;
    const decoder = await page.locator("video").elementHandle();
    const started = Date.now();
    await api(cache, { enabled: false }, "PUT");
    const state = await until("streaming past the withheld offset with no writer", async () => {
      const status = await api(cache, undefined, "GET");
      return Date.parse(status.reportedAt) > started && !status.policy.enabled && status.report.reservedBytes === 0 &&
        status.report.bytesServed > tail.after + audio.size && status;
    }, 45000);
    assert.ok(await decoder.evaluate(v => v.isConnected && !v.paused && !v.error));
    assert.ok((await frame(640)).at > 0);
    const saved = existsSync(partial) ? statSync(partial).size : 0;
    t.diagnostic(`Off after ${Date.now() - started}ms: ${prefixBytes} B before, ${saved} B after, ${state.report.bytesServed} B served, no outstanding reservation; same decoder`);
    assert.ok(!intact(film) && saved <= tail.after);
    return;
  }
  if (during) {
    t.diagnostic(`Withheld response after ${tail.after}, native partial ${statSync(join(tmp, `prefetch-${film.digest}`)).size}`);
    await interrupt(130000, 640);
    t.diagnostic(`After interrupted transfer: ${browserRequests} HTTP media attempts, ${browserTransfers} successful responses`);
    // The guide can fall back to a web stream, then join on the next cut.
    await page.waitForFunction(() => document.querySelector("video")?.currentSrc.startsWith("cuelight-asset:"), null, { timeout: 65000 });
  } else {
    tail.release.resolve();
  }
  await page.waitForFunction(() => {
    const bed = document.querySelector("audio");
    return bed?.currentSrc.startsWith("cuelight-asset:") && !bed.paused && bed.currentTime > 0;
  });
  await until("verified picture and audio", () => intact(audio) && intact(film), 65000);
  const stats = () => api(`nodes/${nodeId}/cache`, undefined, "GET");
  const before = await until("first transfer report", async () => {
    const state = await stats();
    return state.report?.bytesFetched >= total && state;
  }, 45000);
  t.diagnostic(`Before final check: ${before.report.bytesFetched}/${total} native bytes, ${browserTransfers} browser transfers`);
  if (during) {
    // A severed request may lose its unverified prefix. At most one clean
    // retry plus the bytes already delivered before we cut the socket.
    assert.ok(before.report.bytesFetched <= total + tail.after + 65536);
  } else {
    assert.equal(before.report.bytesFetched, total);
    await interrupt(130000, 640);
  }
  const initialTransfers = browserTransfers;
  assert.equal((await frame(640)).local, true);
  // Wait for a new native sample after the guide itself has recovered.
  // The most recent event in the history may still predate the outage.
  const recovered = Date.now();
  const after = await until("fresh native report after restoration", async () => {
    const state = await stats();
    return Date.parse(state.reportedAt) > recovered && state;
  }, 45000);
  t.diagnostic(`${before.reportedAt} → ${after.reportedAt}: ${before.report.bytesFetched} → ${after.report.bytesFetched} native bytes; ${browserRequests} HTTP media requests from browser`);
  assert.equal(after.report.bytesFetched, before.report.bytesFetched);
  assert.equal(browserTransfers, initialTransfers);
  if (!during) assert.equal(browserRequests, 0);
  t.diagnostic(`Verified ${film.size} picture + ${audio.size} audio bytes`);
}

async function channelFixture(t, widths, { height = 180, profiles = 1, fastStart = true } = {}) {
  const stack = await fixture(t, { single: true, async prepare({ api, dir, post, base }) {
    const files = [];
    for (const width of widths) {
      const file = await publish(api, dir, width, 3, height, fastStart);
      const channel = await post(`${base}/channels`, { number: 11 + files.length, name: `Film ${width}` });
      await post(`channels/${channel.id}/blocks`, { title: `Test ${width}`, startsAt: new Date(Date.now() - 2000),
        endsAt: new Date(Date.now() + 240000), mediaId: file.id, seekPolicy: "restart" });
      files.push(file);
    }
    for (const file of files) {
      const ready = await until("poster and profile generation", async () => {
        const item = await api(`media/${file.id}`, undefined, "GET");
        return item.thumbnail && item.renditions?.length === profiles && item;
      }, 30000);
      file.renditions = ready.renditions;
    }
    return files;
  } });
  const { browser, assign, media, origin } = stack;
  await assign({ mediaId: media.id }, "stream", 0);
  const page = await until("guide launch", () => browser.contexts().flatMap(c => c.pages()).find(p => p.url().startsWith(`${origin}/guide/`)));
  await page.getByText(`Film ${widths[0]}`, { exact: true }).first().waitFor({ timeout: 10000 });
  return { ...stack, page };
}

test("Ingest selects only the screen's rendition for native playback", async t => {
  const { page, files: [source], intact, cas, events } = await channelFixture(t, [1920], { height: 1080, profiles: 2, fastStart: false });
  const [width, height] = await page.evaluate(() => [screen.width * devicePixelRatio, screen.height * devicePixelRatio]);
  const profile = Math.max(width, height) >= 1920 && Math.min(width, height) >= 1080 ? "1080p" : "720p";
  const selected = source.renditions.find(r => r.profile === profile);
  assert.ok(selected && selected.digest !== source.digest);
  await page.keyboard.press("Enter");
  const playing = await until("native rendition playback", () => page.evaluate(() => {
    const v = document.querySelector("video");
    if (!v || v.paused || !v.currentTime || !v.videoWidth) return;
    const context = JSON.parse(new URL(location.href).searchParams.get("cuelightScreenContext"));
    return { local: v.currentSrc.startsWith("cuelight-asset:"), width: v.videoWidth, height: v.videoHeight, display: context?.display };
  }), 10000);
  t.diagnostic(`Display ${width}×${height}: ${JSON.stringify(playing)}`);
  assert.ok(playing.local);
  assert.deepEqual([playing.width, playing.height], [selected.width, selected.height]);
  await until("selected rendition cached", () => intact(selected));
  const counters = await until("single authorized transfer", async () =>
    (await events()).find(e => e.type === "app_assets_cache" && e.data.bytesFetched > 0)?.data);
  assert.equal(counters.fetches, 1);
  assert.equal(counters.bytesFetched, selected.size);
  assert.ok(!existsSync(cas(source)) && !existsSync(cas(source.renditions.find(r => r !== selected))));
  t.diagnostic(`Screen ${width}×${height}: ${profile}, ${selected.width}×${selected.height} decoded, ${selected.size} B cached vs ${source.size} B original`);
});

// Optional latency sample. Use the actual kiosk keyboard path and Chromium's
// presentation timestamp, not the network completion or a fixed timer.
if (process.env.CUELIGHT_MEASURE_FLIPS) test("Cold and warm channel flips use one native fetch per film", async t => {
  const widths = Array.from({ length: 20 }, (_, i) => 320 + 8 * i);
  const { page, files, intact, events } = await channelFixture(t, widths);
  let streams = 0;
  page.on("request", request => {
    if (request.method() === "GET" && /\/media\/[^/]+\/content$/.test(new URL(request.url()).pathname)) streams++;
  });
  for (const phase of ["cold", "warm"]) {
    const times = [];
    for (const [index, width] of widths.entries()) {
      const film = files[index].renditions[0];
      assert.equal(intact(film), phase === "warm");
      const watcher = await page.evaluateHandle(width => {
        const result = Promise.withResolvers();
        const timer = setTimeout(() => result.reject(Error(`No first frame for ${width}`)), 10000);
        document.addEventListener("keydown", event => {
          const start = event.timeStamp;
          const track = ({ target }) => {
            if (!(target instanceof HTMLVideoElement) || target.videoWidth !== width) return;
            document.removeEventListener("loadedmetadata", track, true);
            target.requestVideoFrameCallback((_, frame) => {
              clearTimeout(timer);
              result.resolve({ local: target.currentSrc.startsWith("cuelight-asset:"), ms: frame.expectedDisplayTime - start });
            });
          };
          document.addEventListener("loadedmetadata", track, true);
        }, { once: true, capture: true });
        return { first: result.promise };
      }, width);
      await page.keyboard.press(!index && phase === "cold" ? "Enter" : "PageUp");
      const { local, ms } = await watcher.evaluate(w => w.first);
      await watcher.dispose();
      assert.ok(local && ms > 0, `Expected a local frame at ${width}px`);
      times.push(Math.round(ms));
      await until("film verified", () => intact(film));
    }
    times.sort((a, b) => a - b);
    const percentile = p => times[Math.ceil(times.length * p) - 1];
    t.diagnostic(`${phase} input → first frame (ms): n=${times.length}, p50=${percentile(.5)}, p95=${percentile(.95)}, sorted=${times}`);
  }
  assert.equal(streams, 0);
  const counters = await until("transfer count", async () =>
    (await events()).find(e => e.type === "app_assets_cache" && e.data.fetches >= files.length)?.data);
  assert.equal(counters.fetches, files.length);
  t.diagnostic(`Across 40 tunes: ${counters.fetches} native GETs, ${counters.bytesFetched} bytes, no Cable video GETs`);
});

async function coldTune(t, { legacy, live = false } = {}) {
  const tail = legacy ? undefined : { after: Infinity, held: false, release: Promise.withResolvers() };
  const { assign, media, browser, origin, long, intact, events, startsAt } = await fixture(t, { single: true, binary: legacy, tail, live });
  await assign({ mediaId: media.id }, "stream", 0);
  const page = await until("guide launch", () => browser.contexts().flatMap(c => c.pages()).find(p => p.url().startsWith(`${origin}/guide/`)));
  await page.getByText("Long playback", { exact: true }).first().waitFor({ timeout: 10000 });
  assert.equal(await page.evaluate(() => typeof window.cuelightAssets.joinAsset), legacy ? "undefined" : "function");
  assert.equal(intact(long), false);
  let streams = 0;
  page.on("request", request => {
    if (request.method() === "GET" && new URL(request.url()).pathname.endsWith(`/media/${long.id}/content`)) streams++;
  });
  // On live join the decoder needs frames 20 minutes in. Hold only
  // the initial sequential response, well short of that point. A separate
  // bounded range can still reach the requested frame.
  if (tail) tail.after = live ? 128 * 1024 : long.size / 2;
  const start = performance.now();
  try {
    await page.keyboard.press("Enter");
    const { source, position } = await until("cold playback", () => page.evaluate(live => {
      const v = document.querySelector("video");
      if (v?.videoWidth === 512 && v.readyState >= 2 && !v.seeking && !v.paused && v.currentTime > (live ? 1200 : 0.2))
        return { source: v.currentSrc, position: v.currentTime };
    }, live), 6000);
    const elapsed = Math.round(performance.now() - start);
    if (legacy) {
      assert.ok(source.startsWith(`${origin}/`));
      assert.ok(streams > 0);
      t.diagnostic(`Cache-only player: Cable stream playing after ${elapsed} ms`);
      return;
    }
    assert.ok(source.startsWith("cuelight-asset:"));
    await until("artifact response paused", () => tail.held, 2000);
    if (live) {
      assert.ok(Math.abs(position - (Date.now() - startsAt) / 1000) < 2, `Missed live position: ${position}s`);
      t.diagnostic(`Cold live join at ${position.toFixed(1)}s after ${elapsed} ms while the initial GET was blocked at 128 KiB`);
    } else {
      assert.equal(intact(long), false);
      assert.equal(await page.evaluate(async ({ id, digest }) => window.cuelightAssets.resolveAsset(id, digest), long), null);
      t.diagnostic(`Cold playback after ${elapsed} ms with the second half still withheld`);
    }
  } finally {
    tail?.release.resolve();
  }
  await until("verified cache file", () => intact(long));
  const counters = await until("completed transfer", async () =>
    (await events()).find(e => e.type === "app_assets_cache" && e.data.bytesFetched >= long.size)?.data);
  if (live) assert.ok(counters.fetches >= 2, "missing prioritized range");
  else assert.equal(counters.fetches, 1);
  assert.equal(counters.bytesFetched, long.size);
  assert.equal(streams, 0, "guide also requested the Cable stream");
  t.diagnostic(`${counters.fetches} native GET(s), one copy of ${long.size} bytes verified; no Cable stream`);
}

for (const prolonged of [false, true]) {
  test(`Streaming Cable survives a control restart ${prolonged ? "after the slate" : "without a slate"}`, async t => {
    const tail = { after: Infinity, held: false, release: Promise.withResolvers() };
    const { assign, media, browser, origin, server, long, startsAt, stopControl, startControl } =
      await fixture(t, { single: true, live: true, streaming: true, tail });
    await assign({ mediaId: media.id }, "stream", 0);
    const page = await until("guide launch", () => browser.contexts().flatMap(c => c.pages()).find(p => p.url().startsWith(`${origin}/guide/`)));
    await page.getByText("Long playback", { exact: true }).first().waitFor({ timeout: 10000 });
    const reports = [];
    page.on("request", request => {
      if (request.url().endsWith("/signals:exchange")) reports.push(request.postDataJSON().state.state);
    });
    tail.after = 192 * 1024;
    await page.keyboard.press("Enter");
    const playing = () => page.evaluate(() => {
      const video = document.querySelector('[data-runtime-state="player-ready"] video');
      return video && !video.seeking && !video.paused && video.readyState >= 2 && video.currentTime;
    });
    await until("playing a partial response", async () => tail.held && await playing() > 2);
    const original = await page.locator("video").elementHandle();
    const range = page.waitForRequest(r => new URL(r.url()).pathname.endsWith(`/media/${long.id}/content`) &&
      /^bytes=[1-9]/.test(r.headers().range ?? ""), { timeout: 5000 });
    // Drop the open TLS response, not just the listener: otherwise loopback
    // can buffer the whole film before the server even receives SIGTERM.
    const interrupted = performance.now();
    const stopped = stopControl();
    server.enable(false);
    tail.release.resolve();
    await stopped;
    await range;
    if (prolonged) {
      await page.locator('[data-runtime-state="player-failure"]').waitFor({ timeout: 15000 });
      // Sequence allocation also needs control, so an error report can't
      // reach it while down. Require a fresh playing report after recovery.
      reports.length = 0;
    } else {
      await delay(500); // Keep the new range in flight across the restart.
    }
    server.enable(true);
    await startControl();
    const restored = performance.now();
    await until("same channel rejoins live", async () => {
      const position = await playing();
      return position && Math.abs(position - (Date.now() - startsAt) / 1000) < 1.5 &&
        await page.locator("video").evaluate(v => v.buffered.length && v.buffered.end(v.buffered.length - 1) > 120);
    }, 10000);
    if (!prolonged) {
      assert.equal(reports.includes("error"), false);
      assert.ok(await original.evaluate(v => v.isConnected), "replaced the buffered decoder");
    }
    await until("playing report", () => reports.at(-1) === "playing", 5000);
    t.diagnostic(`Control down ${Math.round(restored - interrupted)} ms; live with buffered tail ${Math.round(performance.now() - restored)} ms after health`);
  });
}

test("A film over the native cache budget streams without a competing nomination", async t => {
  const { assign, media, browser, origin, long, events, intact } = await fixture(t, { single: true, cacheBytes: 4 * 1024 * 1024 });
  await assign({ mediaId: media.id }, "stream", 0);
  const page = await until("guide launch", () => browser.contexts().flatMap(c => c.pages()).find(p => p.url().startsWith(`${origin}/guide/`)));
  await page.getByText("Long playback", { exact: true }).first().waitFor({ timeout: 10000 });
  const exclusion = page.waitForResponse(response => {
    const request = response.request();
    return request.method() === "POST" && request.url().endsWith("/assets") &&
      request.postDataJSON().streaming?.includes(long.digest) && response.status() === 204;
  }, { timeout: 15000 });
  await page.keyboard.press("Enter");
  await Promise.all([exclusion, page.waitForFunction(() => {
    const v = document.querySelector("video");
    return v?.currentSrc.startsWith(location.origin + "/") && !v.paused && v.currentTime > 0.2;
  }, null, { timeout: 15000 })]);
  const counters = await until("cache miss reported", async () =>
    (await events()).find(e => e.type === "app_assets_cache" && e.data.misses)?.data);
  assert.equal(counters.bytesFetched, 0);
  assert.equal(intact(long), false);
  t.diagnostic("Native admission declined; Cable streamed the film and control accepted its digest exclusion. No native bytes fetched");
});

test("Cold tune joins one growing native transfer", t => coldTune(t));
test("Cold live tune prioritizes the seek without a second copy", t => coldTune(t, { live: true }));
if (process.env.CUELIGHT_LEGACY_PLAYER) {
  test("Cold tune streams from Cable on a cache-only native player", t => coldTune(t, { legacy: process.env.CUELIGHT_LEGACY_PLAYER }));
}

test("Cable crosses a cut with both services unreachable and stops serving revoked bytes", async t => {
  const { browser, guide, api, assign, events, clips, media, origin, server, grant, long, startsAt, cas, intact, uploaded, fallback } = await fixture(t);
  mkdirSync(dirname(cas(clips[0])), { recursive: true });
  writeFileSync(cas(clips[0]), Buffer.alloc(clips[0].size));
  const page = await proveAppRecovery(t, browser, origin, guide, assign, events, fallback, media);
  await page.keyboard.press("Enter");
  const localWidth = () => page.evaluate(() => {
    const video = document.querySelector("video");
    return video?.currentSrc.startsWith("cuelight-asset:") && !video.paused && video.readyState >= 2 && video.currentTime > 0.25 ? video.videoWidth : 0;
  });
  const capture = async name => {
    if (process.env.CUELIGHT_PROOF_DIR) await page.screenshot({ path: join(process.env.CUELIGHT_PROOF_DIR, `${name}.png`) });
  };
  await until("initial cache repair", () => clips.every(intact), 30000);
  t.diagnostic(`Repaired same-size corrupt CAS file (${clips[0].size} bytes), SHA-256 verified`);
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

  await page.keyboard.press("PageUp");
  await until("long programme admission", () => intact(long), 25000);
  assert.ok(clips.every(c => !existsSync(cas(c))));
  guide.enable(false);
  server.enable(false);
  // Rejoin the already-cached channel offline, without the original stream.
  await page.keyboard.press("PageDown");
  await page.keyboard.press("PageUp");
  await until("offline long programme", async () => (await localWidth()) === 512);
  const position = await proveLongPlayback(page, long, startsAt);
  t.diagnostic(`Offline: 660s programme rejoined live at ${position.toFixed(1)}s after 8s of lag and an invalidated handle`);
  await capture("long");
  server.enable(true);
  guide.enable(true);
  await page.keyboard.press("PageDown");
  await until("re-admission after tune", () => clips.every(intact), 25000);
  assert.equal(existsSync(cas(long)), false);
  await until("re-tuned local playback", async () => [320, 480].includes(await localWidth()));
  t.diagnostic("Priority switch evicted both shorts; tuning back re-fetched both and evicted the long programme");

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
  await page.keyboard.press("1");
  await page.keyboard.press("0");
  await page.keyboard.press("Enter");
  await controls;
  const frame = page.frame({ url: `${origin}/bell-below/play/` });
  assert.ok(frame);
  assert.equal(await page.evaluate(() => typeof window.cuelightAssets?.resolveAsset), "function");
  assert.equal(await frame.evaluate(() => {
    if (window.origin !== "null" || window.cuelightAssets) return false;
    try { return typeof parent.cuelightAssets === "undefined"; }
    catch (error) { return error.name === "SecurityError"; }
  }), true);
  await page.route("**/presentation", route => route.fulfill({ status: 500 }));
  const failedSchedule = page.waitForResponse(r => r.url().endsWith("/presentation") && r.status() === 500, { timeout: 5000 });
  await page.evaluate(() => window.dispatchEvent(new Event("online")));
  await failedSchedule;
  await page.keyboard.press("Enter");
  await frame.getByRole("heading", { name: "Moth market" }).waitFor({ timeout: 3000 });
  t.diagnostic("Schedule HTTP 500: the same healthy web frame remained interactive");
  await page.unroute("**/presentation");
  t.diagnostic("Bell Below: isolated game accepted guide input and could not read parent.cuelightAssets");
  await capture("game");

  await page.unroute(gamePattern);
  guide.enable(false);
  await page.locator('[data-runtime-state="player-failure"] .cable-station-slate').waitFor({ timeout: 20000 });
  assert.equal(await page.locator("iframe").count(), 0);
  t.diagnostic("Lost web origin: local slate, no stale frame");
  await capture("slate");
  guide.enable(true);

  const counters = await until("cache telemetry", async () =>
    (await events()).findLast(e => e.type === "app_assets_cache" && e.data.bytesServed > 0)?.data);
  assert.equal(counters.bytesFetched, 2 * uploaded + long.size);
  assert.ok(counters.hits >= 259);
  t.diagnostic(`CAS: ${long.size + uploaded} unique bytes plus ${uploaded} re-fetched, ${counters.bytesFetched} fetched, ${counters.bytesServed} served`);

  // After a healthy commit the controller only reports "not modified".
  // Verify that a new renderer still boots, even with the asset grant gone.
  await crashRenderer(page);
  const relaunched = await until("relaunch committed app on same assignment", () => {
    assert.ok(browser.isConnected(), "managed crash exited the kiosk");
    return browser.contexts().flatMap(c => c.pages()).find(p => p !== page && p.url().startsWith(`${origin}/guide/`));
  });
  await relaunched.getByText("Offline playback", { exact: true }).first().waitFor({ timeout: 10000 });
  const recovered = await until("second healthy commit", async () => {
    const history = await events();
    return history.filter(e => e.type === "release_healthy" && e.data.generation === 2).length === 2 && history;
  });
  assert.equal(recovered.filter(e => e.type === "release_failed" && e.data.operation === "verify probation").length, 1);
  t.diagnostic("Renderer crashed after commit; fresh guide healthy on generation 2, same kiosk, no reassignment");
});
