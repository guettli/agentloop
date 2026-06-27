import { defineConfig } from "vite";
import { svelte } from "@sveltejs/vite-plugin-svelte";

// Static SPA build for the AgentLoop Web UI (issue #448, PR 2).
//
// Bundler-only: no SvelteKit, no SSR. The output is written into the Go
// package internal/webui/spa/dist so it can be `//go:embed`-ed there (Go embed
// cannot reach across directories with "..", so the bundle lives with its
// embed). The daemon serves it from `/` whenever a bundle is embedded; see
// issue #477 for the removal of the original AGENTLOOP_SPA=on soak gate.
// `base: "/"` keeps the hashed asset references absolute so they resolve at
// /assets/* regardless of the hash route the browser is on.
export default defineConfig({
  root: "frontend",
  base: "/",
  plugins: [svelte()],
  build: {
    outDir: "../internal/webui/spa/dist",
    emptyOutDir: true,
    target: "es2022",
    // The dev proxy below talks to a local daemon; production builds embed.
    sourcemap: false,
  },
  server: {
    // `pnpm --filter ... dev` against a local `agentloop serve` on :8080.
    proxy: {
      "/api": "http://127.0.0.1:8080",
      "/auth": "http://127.0.0.1:8080",
    },
  },
});
