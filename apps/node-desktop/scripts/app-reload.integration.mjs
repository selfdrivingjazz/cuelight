// Run with `node --test scripts/app-reload.integration.mjs` against a dedicated
// desktop dev node showing a published Cable guide (remote + QR on). Requires
// control 0.5.2+, Cable's tune bridge and a currently playable channel. Set
// CUELIGHT_URL, CUELIGHT_TOKEN, CABLE_PUBLIC_URL, CABLE_EDITOR_TOKEN,
// CUELIGHT_TEST_NODE_ID and CABLE_TEST_CHANNEL. Use NODE_EXTRA_CA_CERTS for a private CA.
import assert from "node:assert/strict";
import { randomUUID } from "node:crypto";
import test from "node:test";
import { setTimeout as delay } from "node:timers/promises";

function env(key) {
  assert.ok(process.env[key], `Set ${key}`);
  return process.env[key];
}

async function request(url, token, options) {
  const response = await fetch(url, {
    ...options, redirect: "error", signal: AbortSignal.timeout(15_000),
    headers: { Authorization: `Bearer ${token}`, "Content-Type": "application/json", ...options?.headers },
  });
  assert.ok(response.ok, `${url.pathname}: HTTP ${response.status}`);
  return response.json();
}

test("desktop reloads a Cable guide twice and collects a tune on the latest assignment", async (t) => {
  const node = env("CUELIGHT_TEST_NODE_ID");
  const channel = Number(env("CABLE_TEST_CHANNEL"));
  assert.ok(Number.isInteger(channel) && channel > 0);
  const control = (path, options) => request(new URL(`/api/v1/${path}`, env("CUELIGHT_URL")), env("CUELIGHT_TOKEN"), options);
  const assignment = `nodes/${node}/assignment`;
  const initial = await control(assignment);
  assert.ok(initial.remoteInput && initial.showQr && initial.mediaId);
  const media = await control(`media/${initial.mediaId}`);
  assert.ok(media.appAccess);
  const guide = new URL(media.url);
  assert.equal(guide.origin, new URL(env("CABLE_PUBLIC_URL")).origin);
  const deployment = guide.searchParams.get("deployment");
  assert.ok(deployment);
  const cable = (path, options) => request(new URL(`/api/deployments/${deployment}/${path}`, guide), env("CABLE_EDITOR_TOKEN"), options);
  const current = () => cable(`now-playing?node=${encodeURIComponent(node)}`);
  const tune = (selection) => cable("tune", { method: "POST", body: JSON.stringify({ node, ...selection }) });

  async function expectGuide(generation) {
    // Control keys reports by the issuing assignment, not just by media ID.
    // A healthy player with a stale app grant cannot satisfy both conditions.
    const deadline = Date.now() + 15_000;
    for (;;) {
      const status = await control(`nodes/${node}/status`);
      const report = await current();
      const healthy = status.observedGeneration === generation && status.healthyReleaseDigest === initial.releaseDigest;
      const result = `generation ${generation}: healthy=${healthy}, now_playing=${report.state}, confirmed=${report.confirmed}`;
      if (healthy && report.confirmed && report.state === "guide") {
        assert.equal(status.display.deviceClass, "electron");
        t.diagnostic(result);
        return;
      }
      assert.ok(Date.now() < deadline, result);
      await delay(500);
    }
  }

  let generation = initial.desiredGeneration;
  await expectGuide(generation);
  for (let i = 0; i < 2; i++) {
    const next = await control(assignment, {
      method: "PUT",
      headers: { "If-Match": `"generation:${generation}"`, "Idempotency-Key": randomUUID() },
      body: JSON.stringify({ mediaId: initial.mediaId, deliveryMode: initial.deliveryMode, expectedGeneration: generation }),
    });
    assert.equal(next.desiredGeneration, ++generation);
    assert.equal(next.releaseDigest, initial.releaseDigest);
    assert.ok(next.remoteInput && next.showQr);
    await expectGuide(generation);
  }

  try {
    const result = await tune({ channel });
    assert.ok(result.confirmed, `Channel ${channel}: ${result.state}`);
    const playing = await current();
    assert.ok(playing.confirmed && playing.state === "playing");
    assert.equal(playing.channel.number, channel);
    t.diagnostic(`Channel ${channel}: tune acknowledged, now_playing=${playing.state}`);
  } finally {
    const restored = await tune({ direction: "guide" });
    assert.ok(restored.confirmed && restored.state === "guide");
  }
});
