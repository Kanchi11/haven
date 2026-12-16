/// <reference types="vitest/config" />
import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";

// In development, run the real platform (make dev) and open
// http://console.localhost:8080 after `npm run build`; or `npm run dev`
// with the API proxied through the router at :8080.
export default defineConfig({
  plugins: [react()],
  build: {
    outDir: "dist",
    sourcemap: true,
    // No inline scripts or styles: the console's Content-Security-Policy forbids them.
    assetsInlineLimit: 0,
  },
  server: {
    proxy: { "/api": { target: "http://console.localhost:8080", changeOrigin: false } },
  },
  test: {
    environment: "jsdom",
    globals: true,
    setupFiles: ["./src/test-setup.ts"],
    include: ["src/**/*.test.{ts,tsx}"],
  },
});
