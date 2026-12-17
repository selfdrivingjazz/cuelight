import assert from "node:assert/strict";
import { once } from "node:events";
import { readFileSync } from "node:fs";
import { createServer } from "node:http";
import test from "node:test";
import { chromium } from "@playwright/test";

// Reproduce the static host, including CORS for modules in an opaque frame.
const files = new Map(["index.html", "game.js", "style.css", "art.js", "sdk/controlset.js"].map(name =>
  ["/play/" + (name === "index.html" ? "" : name), new URL("../" + name, import.meta.url)]));
// Existing static wrappers relay the guide's control port without revealing
// the guide to the game. Native guides instead embed the game directly.
const wrapper = `<iframe sandbox="allow-scripts" src="./play/"></iframe><script>
  addEventListener("message", ({ source, origin, data, ports }) => {
    if (source === parent && origin === location.origin && data?.type === "cuelight:connect" && ports.length === 1)
      frames[0].postMessage(data, "*", [ports[0]]);
  });
</script>`;

for (const opaque of [false, true]) test(`Bell Below: ${opaque ? "opaque" : "legacy"} wrapper`, async t => {
  const server = createServer(({ url }, res) => {
    res.setHeader("Content-Type", url.endsWith(".js") ? "text/javascript" : url.endsWith(".css") ? "text/css" : "text/html");
    res.setHeader("Access-Control-Allow-Origin", "*");
    if (files.has(url)) return res.end(readFileSync(files.get(url)));
    if (url === "/") return res.end(wrapper);
    if (url === "/guide") return res.end(`<iframe sandbox="allow-scripts ${opaque ? "" : "allow-same-origin"}" src="${opaque ? "/play/" : "/#cable-sandbox=play/"}"></iframe><iframe src="/sibling"></iframe>`);
    res.end();
  }).listen(0, "127.0.0.1");
  await once(server, "listening");
  t.after(() => server.close());
  const browser = await chromium.launch();
  t.after(() => browser.close());
  const page = await browser.newPage();
  await page.goto(`http://127.0.0.1:${server.address().port}/guide`);
  const child = page.mainFrame().childFrames()[0];
  const game = opaque ? child : child.childFrames()[0];
  assert.equal(await game.locator("h1").textContent({ timeout: 3000 }), "The sunken gate");
  assert.equal(await game.evaluate(() => window.origin), "null");
  // Same origin as the guide, but not the parent. Try both raw input and a
  // port handoff before the real guide connects. Only the latter may win.
  await page.mainFrame().childFrames()[1].evaluate(opaque => {
    const target = opaque ? parent.frames[0] : parent.frames[0].frames[0];
    target.postMessage({ type: "cuelight:input", version: 1, event: { type: "key", key: "2" } }, "*");
    const { port1, port2 } = new MessageChannel();
    target.postMessage({ type: "cuelight:connect", version: 1 }, "*", [port2]);
    port1.postMessage({ type: "input", event: { type: "key", key: "2" } });
  }, opaque);
  const first = await page.evaluate(opaque => new Promise(resolve => {
    const { port1, port2 } = new MessageChannel();
    const deadline = setTimeout(() => resolve("no controls"), 3000);
    port1.onmessage = ({ data }) => {
      clearTimeout(deadline);
      resolve(data.controls.widgets[0].label);
      port1.postMessage({ type: "input", event: { type: "control", revision: data.revision, controlId: "path", value: "1" } });
      port1.close();
    };
    frames[0].postMessage({ type: "cuelight:connect", version: 1 }, opaque ? "*" : location.origin, [port2]);
  }), opaque);
  assert.equal(first, "The sunken gate");
  await game.getByRole("heading", { name: "Moth market" }).waitFor({ timeout: 3000 });
});
