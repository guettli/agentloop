# Running CI locally with Dagger

The agentloop CI pipeline lives in [`.dagger/main.go`](../.dagger/main.go) as a
[Dagger](https://dagger.io) Go module. The GitHub Actions workflow
(`.github/workflows/ci.yml`) and your laptop both run the exact same code in
the exact same container so a green local run implies a green CI run.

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
```

The first call builds the dev container image
(`.devcontainer/Dockerfile`); subsequent calls hit Dagger's layer cache, and
the Go / pnpm / golangci-lint caches are persisted across runs as Dagger
`CacheVolume`s.

## Toolchain versions

All tool versions (Go, Node, pnpm, golangci-lint, redocly, oapi-codegen) are
declared in [`.devcontainer/versions.env`](../.devcontainer/versions.env). Both
the Dockerfile and the renovate `customManager` read from there, so bumping a
version in one place propagates everywhere.

## Editing the pipeline

The pipeline is just Go. To add a new check, write a new exported method on
the `Agentloop` struct in `.dagger/main.go`, then add it to the `Check` fan-out
so CI picks it up. After every edit, run `dagger develop` from `.dagger/` to
regenerate the engine bindings.
