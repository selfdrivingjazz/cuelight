// Run after tsc -p tsconfig.main.json: pnpm exec electron scripts/asset-bridge.integration.cjs
// Use xvfb-run -a on headless Linux. No controller, network or display credentials needed.
const assert = require("node:assert/strict");
const { execFileSync } = require("node:child_process");
const { createHash, randomBytes, randomUUID } = require("node:crypto");
const { once } = require("node:events");
const { createServer } = require("node:http");
const { app, screen } = require("electron");
const { installKioskCrashHandler } = require("../dist-electron/main/kiosk");
const { registerAssetScheme } = require("../dist-electron/main/app-assets");
const { OutputWindows } = require("../dist-electron/main/output-windows");
const { RendererServer } = require("../dist-electron/main/renderer-server");

registerAssetScheme();
installKioskCrashHandler();
let restarts = 0;
function recordRestart(event) { event.preventDefault(); restarts++; }
app.on("before-quit", recordRestart);
app.commandLine.appendSwitch("autoplay-policy", "no-user-gesture-required");
const timeout = setTimeout(() => { console.error("Electron asset bridge timed out"); app.exit(1); }, 20_000);

// Eight seconds of mono 16-bit PCM for real Chromium media decoding and seeking.
const wav = Buffer.alloc(44 + 8 * 16_000);
wav.write("RIFF"); wav.writeUInt32LE(wav.length - 8, 4); wav.write("WAVEfmt ", 8);
wav.writeUInt32LE(16, 16); wav.writeUInt16LE(1, 20); wav.writeUInt16LE(1, 22);
wav.writeUInt32LE(8000, 24); wav.writeUInt32LE(16_000, 28); wav.writeUInt16LE(2, 32); wav.writeUInt16LE(16, 34);
wav.write("data", 36); wav.writeUInt32LE(wav.length - 44, 40);
const id = randomUUID();
const sha256 = createHash("sha256").update(wav).digest("hex");
let token = randomBytes(32).toString("base64url");
const path = `/content/${randomBytes(32).toString("base64url")}`;
const playbackPath = `/content/${randomBytes(32).toString("base64url")}`;
let streaming;
const requests = [];
let revoked = false;
let digest = sha256;

async function listen(handler) {
  const server = createServer(handler).listen(0, "127.0.0.1");
  await once(server, "listening");
  return `http://127.0.0.1:${server.address().port}`;
}

async function run() {
  const native = await listen(async (req, res) => {
    assert.equal(req.headers.authorization, `Bearer ${token}`);
    assert.equal(req.headers.cookie, undefined);
    assert.equal(req.headers.referer, undefined);
    assert.equal(req.headers["x-cuelight-document"], undefined);
    if (req.url === "/app-assets/resolve" || req.url === "/app-assets/play") {
      assert.equal(req.method, "POST");
      let body = "";
      for await (const chunk of req) body += chunk;
      const asset = JSON.parse(body);
      if (revoked || asset.id !== id || asset.sha256 !== sha256) return res.writeHead(404).end();
      return res.end(JSON.stringify({ path: req.url === "/app-assets/play" ? playbackPath : path }));
    }
    assert([path, playbackPath].some(p => req.url === `/app-assets${p}`));
    requests.push([req.method, req.headers.range]);
    if (revoked) return res.writeHead(404).end();
    const range = req.headers.range?.match(/^bytes=(\d+)-(\d*)$/);
    const start = Number(range?.[1] ?? 0);
    const end = range?.[2] ? Number(range[2]) : wav.length - 1;
    if (start > end) return res.writeHead(416, { "Content-Range": `bytes */${wav.length}` }).end();
    res.writeHead(range ? 206 : 200, {
      "Content-Length": end - start + 1, "Content-Type": "audio/wav", "Accept-Ranges": "bytes", "X-Private": token,
      ...(digest && { ETag: `"${digest}"` }), ...(streaming && { "X-Cuelight-Streaming": streaming }),
      ...(range && { "Content-Range": `bytes ${start}-${end}/${wav.length}` }),
    }).end(wav.subarray(start, end + 1));
  });
  const redirected = await listen((_req, res) => res.writeHead(502, { "Content-Type": "text/html" }).end("<body>Unavailable</body>"));
  let outage = false;
  const fallback = execFileSync(require("@ffmpeg-installer/ffmpeg").path, [
    "-loglevel", "error", "-f", "lavfi", "-i", "testsrc2=size=80x48:rate=12:duration=25", "-an",
    "-c:v", "libx264", "-threads", "1", "-preset", "veryfast", "-movflags", "frag_keyframe+empty_moov", "-f", "mp4", "-",
  ]).toString("base64");
  const held = Promise.withResolvers();
  const slowGuide = Promise.withResolvers();
  const slowItem = Promise.withResolvers();
  const site = await listen((req, res) => {
    assert.equal(req.headers.authorization, undefined);
    if (req.url.startsWith("/fallback")) {
      return res.writeHead(200, { "Content-Type": "text/html" }).end(`<video autoplay muted src="data:video/mp4;base64,${fallback}"></video>`);
    }
    if (req.url === "/generated/index.html") {
      return res.writeHead(200, { "Content-Type": "text/html", "Content-Security-Policy": "sandbox allow-scripts; default-src 'none'; script-src 'unsafe-inline'" })
        .end(`<body><script>
          let blocked = false;
          try { localStorage.getItem("test"); } catch { blocked = true; }
          document.body.textContent = JSON.stringify({
            origin: self.origin, blocked, hash: location.hash, search: location.search,
            assets: typeof window.cuelightAssets, node: typeof window.cuelightNode,
            require: typeof window.require, process: typeof window.process
          });
        </script></body>`);
    }
    if (req.url.startsWith("/held")) return held.resolve(res);
    if (req.url.startsWith("/slow-guide")) return slowGuide.resolve(res);
    if (req.url.startsWith("/slow-item")) return slowItem.resolve(res);
    if (req.url.startsWith("/disconnect")) return req.socket.destroy();
    if (req.url.startsWith("/redirect")) return res.writeHead(302, { Location: `${redirected}/other?private` }).end();
    res.writeHead(outage || req.url.startsWith("/error") ? 503 : 200, { "Content-Type": "text/html", "Cache-Control": "public, max-age=86400" });
    if (req.url.startsWith("/nested")) return res.end('<iframe name="nested" src="/error"></iframe>');
    res.end(`<!doctype html><body><script>window.boundAtStart=typeof window.cuelightAssets;history.replaceState(null,'',location.pathname)</script></body>`);
  });
  const display = screen.getPrimaryDisplay();
  const windows = new OutputWindows(false);
  const host = windows.ensure(display.id);
  const apply = () => windows.apply([{ id: "test", displayId: display.id, renderer }], {
    onAir: new Map(renderer.hasOutput() ? [[display.id, "test"]] : []), standby: new Set(),
  });
  const renderer = new RendererServer({ window: () => host, display: () => display, outputChanged: apply, assignmentChanged: apply }, randomUUID());
  const service = await renderer.start();
  const call = (route, method, body) => fetch(service + route, {
    method, headers: { Authorization: `Bearer ${renderer.token}` }, body: JSON.stringify(body),
  });
  const launch = (page, appAssets = { baseUrl: native + "/app-assets", token, join: true }, remote) => call("/v1/windows", "POST", {
    remote,
    kind: "web", url: `${site}/${page}?cuelightScreenContext=%7B%7D#cuelight-token=${randomUUID()}`, ...(appAssets && { appAssets }),
  });
  const contents = () => host.contentView.children.map(view => view.webContents).find(wc => wc.getURL().startsWith(site));
  const resolve = `cuelightAssets.resolveAsset('${id}','${sha256}')`;
  const join = `cuelightAssets.joinAsset('${id}','${sha256}')`;
  const get = url => `fetch('${url}').then(r=>r.ok,()=>false)`;
  apply();
  assert.equal(host.isVisible(), true);
  assert.match(await host.webContents.executeJavaScript("document.body.innerText"), /Waiting for playback/);
  assert.equal(renderer.hasOutput(), false);
  const assign = (generation, releaseDigest) => call("/v1/assignment", "POST", { generation, releaseDigest, changedAt: new Date().toISOString() });
  assert.equal((await assign("0", null)).status, 204);
  assert.equal(host.isVisible(), false);
  assert.equal((await assign("1", sha256)).status, 204);
  assert.equal(host.isVisible(), true);
  assert.equal((await launch("app", { baseUrl: site, token })).status, 400);
  assert.equal((await launch("app")).status, 201);
  const first = contents();
  const js = code => first.executeJavaScript(code);
  assert.equal(await js("boundAtStart"), "object");
  assert.equal(await js("typeof require"), "undefined");
  assert.equal(first.session.isPersistent(), false);
  assert.equal(await js(`cuelightAssets.resolveAsset('${id}','${"0".repeat(64)}')`), null);
  const url = await js(resolve);
  assert.match(url, /^cuelight-asset:\/\/local\/[\w-]{43}$/);
  assert(!url.includes(path.slice(9)));
  assert.deepEqual(await js(`fetch('${url}',{method:'HEAD'}).then(r=>[r.status,r.headers.get('content-length'),r.headers.get('x-private')])`), [200, String(wav.length), null]);
  assert.deepEqual(await js(`fetch('${url}',{headers:{Range:'bytes=8-11'}}).then(async r=>[r.status,r.headers.get('content-range'),await r.text()])`), [206, `bytes 8-11/${wav.length}`, "WAVE"]);
  assert.equal(await js(`fetch('${url}',{headers:{Range:'bytes=${wav.length}-'}}).then(r=>r.status)`), 416);
  assert.deepEqual(requests, [["HEAD", undefined], ["GET", "bytes=8-11"], ["GET", `bytes=${wav.length}-`]]);
  assert.equal(await js(`cuelightAssets.joinAsset('${id}','${"0".repeat(64)}')`), null);
  const joined = await js(join);
  assert.match(joined, /^cuelight-asset:\/\/local\/[\w-]{43}$/);
  const child = async (src, sandbox) => {
    await js(`new Promise(resolve=>{const f=document.createElement('iframe');f.onload=()=>resolve();f.src='${src}';${sandbox ? "f.sandbox='allow-scripts';" : ""}document.body.replaceChildren(f)})`);
    return first.mainFrame.frames[0];
  };
  for (const sandbox of [false, true]) {
    const sub = await child("/child", sandbox);
    assert.equal(await sub.executeJavaScript("typeof window.cuelightAssets"), "undefined");
    assert.equal(await sub.executeJavaScript("try { typeof parent.cuelightAssets } catch (error) { error.name }"), "SecurityError");
    assert.equal(await sub.executeJavaScript(get(url)), false);
    assert.equal(await sub.executeJavaScript(get(joined)), false);
  }
  assert.equal(await js(get(url + "?copy")), false);
  assert.equal(requests.length, 3);
  streaming = sha256;
  assert.equal(await js(get(joined)), false); // ambiguous: both provisional and verified
  digest = undefined;
  assert.equal(await js(get(url)), false); // resolveAsset cannot access a growing object
  assert.deepEqual(await js(`fetch('${joined}',{headers:{Range:'bytes=8-11'}}).then(async r=>[r.status,r.headers.get('x-cuelight-streaming'),await r.text()])`), [206, null, "WAVE"]);
  streaming = "0".repeat(64);
  assert.equal(await js(get(joined)), false);
  streaming = undefined;
  assert.equal(await js(get(joined)), false);
  digest = sha256;
  assert.equal(await js(get(joined)), true); // promotion to verified reads
  // A failed descendant of a healthy programme is not a programme failure.
  await js(`window.failures=[];window.unsubscribe=cuelightAssets.onFrameFailure(failure=>failures.push(failure));void 0`);
  await child("/nested", true);
  await child("/error", true); // unnamed direct child
  for (const [src, origin] of [["/error?private", site], ["/disconnect", site], ["/redirect", redirected]]) {
    const frameName = randomBytes(16).toString("hex");
    const failures = await js(`new Promise(resolve=>{
      const off=cuelightAssets.onFrameFailure(()=>{off();resolve(failures.splice(0))});
      const f=document.createElement('iframe');f.name='${frameName}';f.src='${src}';document.body.replaceChildren(f);
    })`);
    assert.deepEqual(failures, [{ frameName, origin }]);
  }
  await js("unsubscribe()");
  assert.equal(await js(`new Promise((resolve,reject)=>{const audio=new Audio('${url}');document.body.replaceChildren(audio);audio.onerror=()=>reject(Error(audio.error.message));audio.onloadedmetadata=()=>{audio.currentTime=5};audio.onseeked=()=>resolve(audio.currentTime)})`), 5);
  assert(requests.some(([method, range]) => method === "GET" && range === "bytes=0-"));
  digest = "0".repeat(64);
  assert.equal(await js(get(url)), false);
  digest = sha256;
  revoked = true;
  assert.equal(await js(get(url)), false);
  assert.equal(await js(resolve), null);
  assert.equal(await js(join), null);
  revoked = false;
  await first.loadURL(site + "/other");
  assert.equal(await js("boundAtStart"), "undefined");
  assert.equal(await js(get(url)), false);
  // An older native player supplies no join capability. The guide must be
  // able to detect this before it nominates an already-streaming programme.
  const next = await launch("app", { baseUrl: native + "/app-assets", token });
  assert.equal(next.status, 201);
  const second = contents();
  assert.equal(await second.executeJavaScript("typeof cuelightAssets.joinAsset"), "undefined");
  assert.equal(await second.executeJavaScript(get(joined)), false);
  assert.equal(await second.executeJavaScript(get(url)), false);
  const newURL = await second.executeJavaScript(resolve);
  assert.notEqual(newURL, url);
  assert.equal(await second.executeJavaScript(get(newURL)), true);
  assert.equal((await call(`/v1/windows/${(await next.json()).id}`, "DELETE")).status, 204);
  assert.equal(await second.executeJavaScript(get(newURL)), false);
  assert.equal(await second.executeJavaScript(resolve), null);
  assert.equal((await launch("app")).status, 201);
  const third = contents();
  const live = await third.executeJavaScript(resolve);
  assert.equal(await third.executeJavaScript(get(live)), true);
  assert.equal((await assign("2", sha256)).status, 204);
  assert.equal(renderer.hasOutput(), false);
  const current = await launch("app");
  assert.equal(current.status, 201);
  const currentPath = `/v1/windows/${(await current.json()).id}`;
  const activeUrl = await contents().executeJavaScript(resolve);
  assert.equal(await contents().executeJavaScript(get(live)), false);
  assert.equal((await launch("redirect")).status, 502);
  assert.equal((await call(currentPath, "GET")).status, 200);
  assert.equal(await contents().executeJavaScript(get(activeUrl)), true);
  // A different assignment must invalidate the previous privileged document.
  assert.equal((await assign("3", sha256)).status, 204);
  outage = true;
  assert.equal((await launch("app")).status, 502);
  assert(!renderer.hasOutput() && host.isVisible());
  assert.equal(contents(), undefined);
  // The native retry remints both grants without a new assignment notification.
  outage = false;
  token = randomBytes(32).toString("base64url");
  const recovered = await launch("app");
  assert.equal(recovered.status, 201);
  assert.equal((await call(`/v1/windows/${(await recovered.json()).id}`, "GET")).status, 200);
  assert.equal(await contents().executeJavaScript(get(live)), false);
  assert.equal(await contents().executeJavaScript(`(${resolve}).then(url=>fetch(url)).then(r=>r.ok)`), true);
  assert.equal((await launch("app", null)).status, 201);
  assert.equal(await contents().executeJavaScript("boundAtStart"), "undefined");

  // Native leaves a healthy rollback session alive during app retries.
  const bridge = await call("/v1/windows", "POST", { kind: "bridge", url: site + "/fallback", remote: { url: site + "/old", showQr: true } });
  assert.equal(bridge.status, 201);
  const bridgePath = `/v1/windows/${(await bridge.json()).id}`;
  const video = contents();
  const surfaces = host.contentView.children.map(view => view.webContents.id);
  const sample = async () => {
    assert.equal((await call(bridgePath, "GET")).status, 200);
    assert.equal(contents(), video);
    assert.deepEqual(host.contentView.children.map(view => view.webContents.id), surfaces);
    assert.equal(video.isAudioMuted(), false);
    return video.executeJavaScript("new Promise(resolve=>document.querySelector('video').requestVideoFrameCallback((_,frame)=>resolve(frame.mediaTime)))");
  };
  let position = await sample();
  const pending = launch("held", undefined, { url: site + "/new", showQr: true });
  const unavailable = await held.promise;
  const during = await sample();
  assert(during > position);
  unavailable.writeHead(503, { "Content-Type": "text/html" }).end("<body>Unavailable</body>");
  assert.equal((await pending).status, 502);
  position = during;
  for (const appAssets of [undefined, null]) {
    assert.equal((await launch("error", appAssets)).status, 502);
    const after = await sample();
    assert(after > position, `fallback restarted or stalled: ${position} -> ${after}`);
    position = after;
  }
  const retired = once(video, "destroyed");
  const replacement = await launch("app", undefined, { url: site + "/new", showQr: true });
  assert.equal(replacement.status, 201);
  await retired;
  assert.equal((await call(bridgePath, "GET")).status, 404);
  const probation = `/v1/windows/${(await replacement.json()).id}`;
  assert.equal((await call(probation, "GET")).status, 200);
  const candidate = contents();
  const priorHandle = await candidate.executeJavaScript(resolve);
  async function crash(page) {
    const gone = once(page, "render-process-gone");
    page.debugger.attach();
    await Promise.race([gone, page.debugger.sendCommand("Page.crash")]);
    assert.notEqual((await gone)[1].reason, "clean-exit");
  }
  const closed = once(candidate, "destroyed");
  await crash(candidate);
  await closed;
  assert.equal(restarts, 0);
  assert.equal((await call(probation, "GET")).status, 404);
  assert.equal((await call(probation, "DELETE")).status, 404);
  assert(!renderer.hasOutput() && host.isVisible());

  // Native rolls back its last committed output and retries the same app
  // assignment with fresh credentials, without restarting Electron.
  const rollback = await call("/v1/windows", "POST", { kind: "bridge", url: site + "/fallback" });
  assert.equal(rollback.status, 201);
  const rollbackPath = `/v1/windows/${(await rollback.json()).id}`;
  assert.equal((await call(rollbackPath, "GET")).status, 200);
  const restored = contents();
  const frameTime = () => restored.executeJavaScript("new Promise(resolve=>document.querySelector('video').requestVideoFrameCallback((_,frame)=>resolve(frame.mediaTime)))");
  const start = await frameTime();
  assert(await frameTime() > start);
  token = randomBytes(32).toString("base64url");
  const retry = await launch("app");
  assert.equal(retry.status, 201);
  assert.equal((await call(`/v1/windows/${(await retry.json()).id}`, "GET")).status, 200);
  assert.equal((await call(rollbackPath, "GET")).status, 404);
  assert.equal(await contents().executeJavaScript(get(priorHandle)), false);
  assert.equal(await contents().executeJavaScript(`(${resolve}).then(url=>fetch(url)).then(r=>r.ok)`), true);

  // Hold the guide response across several complete playlist items. The
  // initial item and subsequent web items are ordinary sites, even if their
  // URLs happen to contain app launch fields.
  const item = (kind, path, scheduleTransition = true) => call("/v1/windows", "POST", {
    kind, url: site + path, scheduleTransition,
  });
  const playlistWeb = "/programme?cuelightScreenContext=custom#cuelight-token=custom";
  const initial = await item("web", playlistWeb, false);
  assert.equal(initial.status, 201);
  assert.equal(await contents().executeJavaScript("typeof cuelightAssets"), "undefined");
  const loading = launch("slow-guide");
  const guideResponse = await slowGuide.promise;
  let previous = (await initial.json()).id;
  for (const [kind, path] of [["bridge", "/blank.html"], ["web", playlistWeb], ["bridge", "/fallback"]]) {
    const nextItem = await item(kind, path);
    assert.equal(nextItem.status, 201);
    const current = (await nextItem.json()).id;
    assert.equal((await call(`/v1/windows/${previous}`, "DELETE")).status, 404);
    assert.equal((await call(`/v1/windows/${current}`, "GET")).status, 200);
    assert.equal(contents().getURL().split("?")[0], site + path.split("?")[0]);
    assert.equal(await contents().executeJavaScript("document.visibilityState"), "visible");
    previous = current;
  }
  assert(await contents().executeJavaScript(`new Promise(resolve=>{
    const v=document.querySelector('video');
    v.requestVideoFrameCallback((_,a)=>v.requestVideoFrameCallback((_,b)=>resolve(b.mediaTime>a.mediaTime)));
  })`));

  // The app wins while a fourth boundary is in flight. That transition
  // and any later POST from the retiring schedule must not reclaim the view.
  const late = item("web", "/slow-item");
  const lateResponse = await slowItem.promise;
  guideResponse.writeHead(200, { "Content-Type": "text/html" }).end("<body>Guide</body>");
  const guide = await loading;
  assert.equal(guide.status, 201);
  lateResponse.end("late");
  assert.equal((await late).status, 409);
  assert.equal((await item("bridge", "/blank.html")).status, 409);
  assert.equal((await call(`/v1/windows/${(await guide.json()).id}`, "GET")).status, 200);
  assert.equal(await contents().executeJavaScript("typeof cuelightAssets"), "object");

  // The exemption must not leak to plain websites after an app launch.
  assert.equal((await launch("app", null)).status, 201);
  assert.equal((await call("/v1/windows", "POST", { kind: "web", url: site + "/generated/index.html" })).status, 201);
  assert.deepEqual(JSON.parse(await contents().executeJavaScript("document.body.innerText")), {
    origin: "null", blocked: true, hash: "", search: "",
    assets: "undefined", node: "undefined", require: "undefined", process: "undefined",
  }, "generated web page has an opaque origin, no storage, bridges or Node globals");
  assert.equal((await call("/v1/windows", "POST", { kind: "web", url: site + "/ordinary" })).status, 201);
  const quitting = once(app, "before-quit");
  await crash(contents());
  await quitting;
  assert.equal(restarts, 1);
  app.off("before-quit", recordRestart);
  await renderer.close();
  windows.closeAll();
  console.log("PASS: cold slate, isolated preload, joined and verified ranges, legacy bridge, media decode, seeks, subframes, failed frames, revocation, navigation, relaunch, ordinary web, continuous fallback playback and handoff, Page.crash rollback and retry, playlist boundaries during app staging");
}

app.whenReady().then(run).then(() => { clearTimeout(timeout); app.exit(); }, error => { console.error(error); app.exit(1); });
