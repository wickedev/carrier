import { defineConfig } from "vitest/config";
import react from "@vitejs/plugin-react";
import tailwindcss from "@tailwindcss/vite";
import { fileURLToPath } from "node:url";

const pkg = (p: string) => fileURLToPath(new URL(p, import.meta.url));

// The unified Go carrier server the dev server proxies `/api` and `/v1` to
// (its CARRIER_ADDR default is :8080). Overridable via env so scripts/dev.sh
// can point at a conflict-avoiding port.
const carrierTarget = process.env.CARRIER_PROXY_TARGET || "http://localhost:8080";

export default defineConfig({
  plugins: [react(), tailwindcss()],
  resolve: {
    // Map workspace packages to their TS source so Vite transpiles them directly
    // (the packages publish source, not a build).
    alias: {
      "@carrier/contract": pkg("../../packages/contract/src/index.ts"),
      "@carrier/ui": pkg("../../packages/ui/src/index.ts"),
      "@carrier/carrier-client": pkg("../../packages/carrier-client/src/index.ts"),
    },
  },
  server: {
    // Overridable via env so `make dev` can pick conflict-avoiding ports.
    port: Number(process.env.WEB_PORT) || 35173,
    proxy: {
      // The unified carrier server is the only origin the app talks to:
      // `/api/*` is the browser control plane (cookie auth, incl. the session
      // SSE stream) and `/v1/*` the machine API — both mounted at the same
      // paths there, so no rewrite.
      "/api": { target: carrierTarget, changeOrigin: true },
      "/v1": { target: carrierTarget, changeOrigin: true },
    },
  },
  test: {
    environment: "jsdom",
    globals: true,
    setupFiles: ["./src/test/setup.ts"],
  },
});
