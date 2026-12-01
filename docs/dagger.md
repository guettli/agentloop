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
   ver=$(sed -n 's/^  DAGGER_VERSION: "\(.*\)"/\1/p' .github/workflows/dagger.yml)
   curl -fsSL https://dl.dagger.io/dagger/install.sh |
     DAGGER_VERSION="$ver" BIN_DIR=/usr/local/bin sh
   ```

   That reads the version CI uses straight from the workflow, so a local run
   exercises the same CLI. The `engineVersion` in
   [`.dagger/dagger.json`](../.dagger/dagger.json) is *not* that pin: it is the
   minimum the module is known to work against (a floor), and it is what
   decides which API naming the module code is written in, so it moves only
   when the module itself needs it to.

## CLI / engine version lock-step

CLI and engine must be the exact same version. Left alone, they are: the CLI
provisions an engine of its own version, both locally and on the GitHub-hosted
CI runner, so `DAGGER_VERSION` pins both ends. The mismatch only exists when
the CLI is pointed at an engine somebody else provisioned — a shared engine via
`DAGGER_ENGINE` — and then it is worth knowing how it surfaces, because it does
not surface as a version problem.

The network is healthy, the session handshake succeeds, and the run fails
afterwards on whatever part of the API only one of the two sides knows about. A
`1.0.0-beta.27` CLI against an engine still running `v0.21.11` connected,
logged both versions, and then aborted module loading with `Cannot query field
"asCollection" on type "TypeDef"` — which reads like a broken Dagger module,
not a version pin (#1517, #1518).

So when `dagger check` fails against a shared engine for no apparent reason,
read the `connected` line in the log first:

```
INF connected name=dagger-engine-… client-version=v1.0.0-beta.27 server-version=v0.21.11
```

If those two versions differ, that is the bug, whatever the later error says.
Compare the release part only — the engine reports a build-metadata suffix the
CLI pin does not have, so `client-version=v1.0.0-beta.27` against
`server-version=v1.0.0-beta.27+400b82d6` is a match, not a mismatch.

Fix it by moving the *engine* to the version the CLI is pinned to, not by
reverting `DAGGER_VERSION` — reverting just re-opens the same gap from the
other side. That is how #1518 was resolved while CI still used a shared engine:
the engine went to `v1.0.0-beta.27+400b82d6`, matching the `1.0.0-beta.27` CLI
pin, and CI went green with the pin untouched. Renovate still groups Dagger
bumps into a "dagger lock-step" PR and never automerges them, so a beta bump
gets a human look before any shared engine has to follow it.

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
