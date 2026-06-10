import { defineConfig } from "vite";
import { svelte } from "@sveltejs/vite-plugin-svelte";

// Vite outputs to ./dist/, which the Go server embeds via //go:embed
// frontend/dist (see internal/webui/server.go). `emptyOutDir` keeps the
// embedded assets in lockstep with the latest build so a stale file from a
// previous run cannot leak into the binary.
export default defineConfig({
  plugins: [svelte()],
  build: {
    outDir: "dist",
    emptyOutDir: true,
    sourcemap: false,
  },
});
