import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";
import path from "node:path";

// Vite config for the Image Mover Dashboard SPA.
//
// During `npm run dev` we proxy /api/* and /healthz to the local
// backend (assumed at :8080) so the React dev server can hit the Go
// handlers without CORS. In production the same Go binary serves the
// built bundle at / via --static-dir, so the proxy is a dev-only
// convenience.
export default defineConfig({
  plugins: [react()],
  resolve: {
    alias: { "@": path.resolve(__dirname, "src") },
  },
  build: {
    outDir: "dist",
    emptyOutDir: true,
    sourcemap: true,
  },
  server: {
    port: 5173,
    proxy: {
      "/api": "http://localhost:8080",
      "/healthz": "http://localhost:8080",
      "/readyz": "http://localhost:8080",
    },
  },
});
