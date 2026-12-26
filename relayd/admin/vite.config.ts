import { defineConfig } from "vite";

export default defineConfig({
  base: "/dashboard/",
  oxc: { jsx: { runtime: "automatic", importSource: "preact" } },
  build: {
    outDir: "../ui",
    emptyOutDir: true,
    assetsInlineLimit: 0,
    reportCompressedSize: false,
  },
  server: {
    // RELAYD points the dev server at a running relayd.
    proxy: { "/api": { target: process.env.RELAYD ?? "http://127.0.0.1:8080", changeOrigin: false } },
  },
});
