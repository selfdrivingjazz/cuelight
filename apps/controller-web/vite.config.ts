import { readFileSync } from "node:fs";
import react from "@vitejs/plugin-react";
import { defineConfig } from "vitest/config";
import type { ProxyOptions } from "vite";

const controllerProxy = process.env.VITE_CONTROLLER_PROXY;
const controllerToken = process.env.CUELIGHT_CONTROLLER_DEV_OPERATOR_TOKEN;
const apiProxy: ProxyOptions | undefined = controllerProxy ? {
  target: controllerProxy,
  secure: false,
  configure(proxy) {
    if (!controllerToken) return;
    proxy.on("proxyReq", (request) => {
      if (!request.getHeader("Authorization") && !request.path.startsWith("/api/v1/remote/") && !request.path.startsWith("/api/v1/browser-node/") && !request.path.startsWith("/api/v1/app/")) request.setHeader("Authorization", `Bearer ${controllerToken}`);
    });
  },
} : undefined;
export default defineConfig(({ mode }) => ({
  // Separate output: a phone-only host must not have to serve dashboard chunks.
  ...(mode === "remote" ? {
    base: "/remote/",
    build: { outDir: "dist/remote", rollupOptions: { input: "remote.html" } },
  } : mode === "editor" ? {
    base: "/control/",
    build: { outDir: "dist/control", rollupOptions: { input: "editor.html" } },
  } : {}),
  plugins: [react(), {
    name: "phone-entry",
    configureServer(server) {
      server.middlewares.use((req, _res, next) => {
        if (req.url?.startsWith("/remote/")) req.url = "/remote.html";
        next();
      });
    },
  }],
  define: { __CUELIGHT_VERSION__: JSON.stringify(readFileSync(new URL("../../VERSION", import.meta.url), "utf8").trim()) },
  server: {
    // Extra dev-server hostnames (e.g. a tailnet name), comma-separated.
    allowedHosts: (process.env.CUELIGHT_DEV_ALLOWED_HOSTS ?? "").split(",").map((host) => host.trim()).filter(Boolean),
    // The control plane answers CORS itself (the /api/v1/app API allows any origin).
    cors: false,
    ...(apiProxy ? { proxy: { "/api/v1": apiProxy, "/health": { target: controllerProxy!, secure: false }, "^/node(/|$)": { target: controllerProxy!, secure: false } } } : {}),
  },
  test: { include: ["src/**/*.test.{ts,tsx}"] },
}));
