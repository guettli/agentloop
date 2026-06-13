## Goal
Log the agentloop build version exactly once at daemon startup so operators can identify the deployed build from the daemon log.

## Existing pieces to reuse
- `internal/buildinfo` already wraps `runtime/debug.ReadBuildInfo()` and stamped `-ldflags` values.
- `buildinfo.Get().String()` already returns a one-line summary like `agentloop dev (a1b2c3d4e5f6) built 2026-06-12T... linux/amd64 go1.26.x` and falls back to `dev` / empty fields when no info is available — that matches the "fall back to unknown" intent without introducing the literal word "unknown".
- `newVersionCmd` already prints the same string, so we get one canonical formatter.

## Change

**`daemon.go` (`newDaemonCmd().RunE`)** — add a single log line as the very first action inside `RunE`, before `k8s.RequireInCluster()`:

```go
log.Printf("agentloop daemon: build %s", buildinfo.Get().String())
```

Add `"github.com/guettli/agentloop/internal/buildinfo"` to the import block at `daemon.go:14-19`.

Placement rationale: putting it first guarantees the line is emitted even when the cluster check fails (the most common cause of an operator inspecting startup logs). It is the only such log call in the daemon path, so it cannot fire twice.

## Tests

**`daemon_test.go`** — add `TestDaemonStartupLogsBuildVersion`:
- Capture `log` output by calling `log.SetOutput(&buf)` (restore in `t.Cleanup`).
- Invoke the new statement directly via a small helper or by extracting the log call into a tiny package-level `logStartupBuildInfo()` function that `RunE` calls — keeps the test from having to spin up a full cobra command / cluster.
- Assert the captured buffer contains `"agentloop daemon: build "` and the substring returned by `buildinfo.Get().String()`.
- Assert the line appears exactly once.

Preferred approach: extract a 2-line `logStartupBuildInfo()` in `daemon.go` so the test stays unit-level and doesn't touch cobra or `k8s.RequireInCluster()`.

## Out of scope
- `scheduler` subcommand: issue scopes this to the daemon. Not changing it keeps the diff minimal; can be revisited in a follow-up if operators want symmetric logging.
- Web UI footer / `/version` CLI: already wired through `buildinfo`, no change needed.
- New dependencies: none — `internal/buildinfo` and `log` are already in use.

## Acceptance check
- `go test ./...` — covers the new unit test alongside the existing suite.
- Manual: `go run . daemon` (outside a cluster) emits the build line before the cluster-membership error and nothing duplicates it.
