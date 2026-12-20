import { randomBytes } from "node:crypto";
import { expect, test } from "@playwright/test";
import { createServer, type ViteDevServer } from "vite";

// The editor is a separate entry and build mode from the operator dashboard.
test.describe("library editor sign-in", () => {
  test.describe.configure({ mode: "default" });
  let server: ViteDevServer;
  let origin: string;
  test.beforeAll(async () => {
    server = await createServer({ mode: "editor", server: { host: "127.0.0.1", port: 0, hmr: false } });
    await server.listen();
    origin = new URL(server.resolvedUrls!.local[0]!).origin;
  });
  test.afterAll(async () => { await server.close(); });

  for (const reason of ["expiry", "401"]) {
    test(`removes the editor credential on ${reason}`, async ({ page }) => {
      const token = `cuelight_editor_${randomBytes(32).toString("base64url")}`;
      const now = new Date("2026-12-01T00:00:00Z");
      await page.clock.install({ time: now });
      const stored = () => page.evaluate(() => sessionStorage.getItem("cuelight.library.editorToken"));
      await page.route("**/control/library/*", async route => {
        await route.fulfill({ response: await route.fetch({ url: `${origin}/control/editor.html` }) });
      });
      await page.route("**/control/api/v1/**", async route => {
        const request = route.request();
        expect(request.headers().authorization === `Bearer ${token}`).toBeTruthy();
        const path = new URL(request.url()).pathname;
        if (path.endsWith("/session")) {
          await route.fulfill({ json: { actorId: "editor", scopes: ["library_edit"], expiresAt: new Date(now.getTime() + 60_000) } });
        } else if (path.endsWith("/media")) {
          await route.fulfill({ status: 401 });
        } else {
          await route.fulfill({ json: { items: [], page: { hasMore: false } } });
        }
      });
      await page.goto(`${origin}/control/library/playlists#token=${token}`);
      await expect(page.getByRole("navigation", { name: "Library" })).toBeVisible();
      expect(await stored() === token).toBeTruthy();
      expect(new URL(page.url()).hash).toBe("");
      if (reason === "expiry") {
        await page.clock.fastForward(60_000);
      } else {
        await page.getByRole("link", { name: "Media", exact: true }).click();
      }
      await expect(page.getByRole("heading", { name: "Sign in to Cuelight" })).toBeVisible();
      expect(await stored()).toBeNull();
    });
  }
});
