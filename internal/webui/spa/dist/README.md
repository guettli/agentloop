# Web UI SPA bundle (build artifact — not committed)

This directory holds the built Svelte/Vite single-page app that the agentloop
binary embeds and serves at `/` (see [`../embed.go`](../embed.go), which does
`//go:embed all:dist`).

**The bundle itself is not committed.** Vite writes content-hashed filenames
(`assets/index-<hash>.js`, `index.html`), so every frontend change produced a
new set of files and churned the diff of every unrelated PR. It is now treated
as the build artifact it is — produced fresh where it is needed:

- **CI:** `.dagger` builds it (`withSPA`) before the Build/Test/Doctor checks.
- **Docker image:** the `spa` stage in [`docker/Dockerfile`](../../../../docker/Dockerfile)
  builds it and hands it to the Go build stage.
- **Locally:** run `task build:spa` (or `pnpm run build:spa`).

Everything here except this README is gitignored (see the repo-root
`.gitignore`). This README is tracked for two reasons:

1. It documents why the directory looks empty in a fresh checkout.
2. `//go:embed all:dist` fails to compile if `dist/` contains no files, so a
   tracked placeholder keeps `go build` working before anyone has built the UI.
   A binary built without the bundle compiles and runs but serves no Web UI
   (`spa.HasIndex()` reports false and the daemon logs a warning).

Because this file must survive a rebuild, `build:spa` cleans only Vite's own
outputs (`assets/`, `index.html`) rather than emptying the whole directory, and
`vite.config.ts` sets `emptyOutDir: false` to match.
