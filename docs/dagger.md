# Running CI locally with Dagger

The full agentloop CI pipeline lives in [`.dagger/main.go`](../.dagger/main.go)
as a [Dagger](https://dagger.io) Go module; `task ci` runs it in the dev
container image. On GitHub, PR CI (`.github/workflows/ci.yml`) runs the same
checks as native parallel jobs calling the Taskfile targets, because a cold
Dagger engine on a hosted runner took about 20 minutes. The Dagger pipeline
itself runs on main and weekly (`.github/workflows/dagger.yml`) so it keeps
working. When you add a check, add it to both: a `Check` step here and a job
step in `ci.yml`.

## One-time setup

1. Install Docker (or any container runtime Dagger recognises).
2. Install the Dagger CLI:

   ```sh
   curl -fsSL https://dl.dagger.io/dagger/install.sh | BIN_DIR=/usr/local/bin sh
   ```

   The version pin lives in [`.dagger/dagger.json`](../.dagger/dagger.json) —
   keep your local CLI at the same version to avoid silent engine drift.

## Running the pipeline

```sh
# Full pipeline (matches CI):
task ci

# Or pick a single step:
dagger -m .dagger call fmt           --source=.
dagger -m .dagger call vet           --source=.
dagger -m .dagger call lint          --source=.
dagger -m .dagger call openapi-lint  --source=.
dagger -m .dagger call codegen-drift --source=.
dagger -m .dagger call build         --source=.
dagger -m .dagger call test          --source=.
dagger -m .dagger call test-race     --source=.
```

`check` skips `vet`, `build` and `test`: golangci-lint runs govet, `test-race`
runs the same tests, and `doctor` builds every package. They stay callable for
a quick local run.

The first call builds the dev container image
(`.devcontainer/Dockerfile`); subsequent calls hit Dagger's layer cache, and
the Go / pnpm / golangci-lint caches are persisted across runs as Dagger
`CacheVolume`s.

`golangci-lint` is fetched by the Dagger module itself (via `dag.HTTP()` in
`.dagger/main.go`) rather than baked into the dev container image, so its
tarball is content-addressed in the Dagger engine cache and survives across
runs even when GitHub Releases is intermittently returning 5xx errors — see
#570. The trade-off is that opening the dev container in VS Code no longer
gives you the `golangci-lint` binary out of the box; invoke lint checks via
`dagger call lint --source=.` (or the full `task ci`) instead of running the
bare tool.

## Toolchain versions

All tool versions (Go, Node, pnpm, golangci-lint, redocly, oapi-codegen) are
declared in [`.devcontainer/versions.env`](../.devcontainer/versions.env).
The `golangci-lint` pin is duplicated as a `golangciVersion` constant in
[`.dagger/main.go`](../.dagger/main.go) — keep both in sync when bumping.

## Editing the pipeline

The pipeline is just Go. To add a new check, write a new exported method on
the `Agentloop` struct in `.dagger/main.go`, then add it to the `Check` fan-out
so CI picks it up. There is no codegen step to run: the engine regenerates the
bindings whenever it loads the module (`dagger develop` is gone since Dagger 1.0).
