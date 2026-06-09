I have enough context. Writing the plan.

## Goal

Replace per-issue `agent.lock` files and `/proc` liveness with dispatcher-driven Job-status checks. After this lands, **the worker Job is the lock**: nothing reads `/proc/<pid>` and nothing writes `agent.lock`.

## Concrete changes

### 1. Extend `agent.Dispatcher` (`internal/agent/dispatcher.go`)

Add two methods so the loop can stop owning liveness:

- `ListLive(ctx) ([]Inflight, error)` — returns one entry per active worker for this loop, with the issue number recovered from the `agentloop.io/issue` Job label.
- `Stop(ctx, Inflight) error` — best-effort delete the Job (replaces the SIGTERM in `killOrphan`).

Introduce `agent.Inflight` (value type) carrying the bits the loop needs:
```go
type Inflight struct {
    Number int    // issue number (from agentloop.io/issue label)
    Job    string // Job name (formerly lock.Info.Match)
}
```
`Start` returns an `Inflight`; `Live(Inflight) bool` replaces `Live(lock.Info)`. `lock.Info` and the lock package itself go away.

### 2. K8s plumbing (`internal/k8s/`)

- `Client.ListJobs(ctx, namespace, labelSelector)` — `GET /apis/batch/v1/namespaces/<ns>/jobs?labelSelector=…`.
- `Client.DeleteJob(ctx, namespace, name)` — `DELETE …/jobs/<name>?propagationPolicy=Background`.
- `JobDispatcher.ListLive`: select on `agentloop.io/loop=<LoopName>`, filter to `!Done() && Failed == 0`, read `agentloop.io/issue` from each Job's labels into `Inflight.Number`. Reuse `liveCache` for the per-Job results so a busy webui tail does not amplify into N API calls.
- `JobDispatcher.Stop`: delete the Job; cache-poison the entry as `live=false`.

### 3. Loop runner (`internal/loop/`)

Take a single in-flight snapshot at the top of each tick and pass it through:

- New `Runner.tickInflight(ctx) ([]Inflight, error)` called once in `Run` before `reconcile` / `watchdog` / `finish` / `start`. Replaces `listLiveLocks` (delete `internal/loop/locks.go`).
- Replace every `r.isHeldLive(r.lockPath(n))` with a lookup in the snapshot:
  - `eligible` (loop.go:1965): "issue N in snapshot?"
  - `finish` per-issue check (loop.go:807): same.
  - `summary.go:173` (`updateIssueSummary`): same; drop `livePID` (always 0 in K8s anyway).
- Replace `killOrphan(info)` with `r.dispatcher().Stop(ctx, inflight)`. Drop the `syscall.Kill` / `info.PID > 0` branch.
- Delete every `lock.Write(r.lockPath(n), info)` (≈9 sites in `loop.go`, `automerge.go`); the Job *is* the record.
- Delete every `lock.Release(r.lockPath(...))` (≈8 sites); ditto.
- Delete `lockFile`, `r.lockPath`, `Runner.live`, `Runner.isHeldLive`. Move the surviving `metaDirNumber` from `locks.go` into `loop.go`.

The `prompt` lookup keyed off `meta.Store.Get(promptKey)` stays as-is — `Inflight` is paired with it inside `reconcile`/`watchdog` the same way `liveLock` is today.

### 4. Web UI (`internal/webui/`)

- `Server` gains a `Dispatcher func(loopName string) (agent.Dispatcher, error)` factory, wired from `serve.go` the same way `scheduler.go` builds its `dispatcherFactory`. The factory caches dispatchers per loop name so each request is one `ListLive` at most.
- `data.go`:
  - Drop `IssueView.LockPID` / `LockMatch`; rename `HasLock`/`LockLive` to `Running` (single bool fed by `ListLive`).
  - Drop `GlobalLockFile`, `GlobalLock()`, `GlobalLockView`, the dashboard `Lock` field, and the dashboard template's global-lock block.
  - `classify`: collapse `PhaseRunning`/`PhaseStale` into `PhaseRunning` — there is no "stale" without a filesystem lock. `SummaryView.StaleLocks` and `LoopBadge`'s stale-lock contribution go away.
- `tail.go`: replace `lock.IsHeldLive(lockPath)` polling with `dispatcher.Live(inflight)` (looked up once on entry); send `end{reason: "crashed"}` when `Live` flips false mid-stream, same semantics as today.
- Templates: remove the `Global lock` row from `dashboard.html`, `LockPID`/`LockMatch` cells from `loop.html` / `issue.html`.

### 5. CLI / status

- `main.go`: delete `globalLockFile` const.
- `status.go`: delete `printGlobalLock` and the per-issue `Lock:` row. `status` is offline by design (no tracker, no API server) — it shouldn't sprout a K8s call just to keep the row, so the row goes.
- `status_test.go`: delete `TestPrintStatusReportsGlobalLock` and the lock assertions in the per-issue test.

### 6. Delete `internal/lock`

After steps 1–5, `internal/lock/lock.go` has no callers. Delete the package and `internal/lock/lock_test.go`.

### 7. Tests

- Delete `internal/loop/dispatcher_test.go` (`localTestDispatcher` exists only to drive `/proc` liveness; no production code path is testing this any more).
- Replace it with `internal/loop/fakedispatcher_test.go`: an in-memory fake implementing `Start`/`Live`/`Stop`/`ListLive` against a `map[int]bool` of running issues. Tests flip entries to simulate crash, orphan, hung-but-alive, etc.
- Rewrite the ~40 `lock.Write(r.lockPath(n), …)` / `lock.Read(r.lockPath(n))` call sites in `internal/loop/loop_test.go`, `locks_test.go`, `summary_test.go`, `ci_workflow_test.go` to mutate the fake dispatcher's state instead.
- `internal/webui/tail_test.go`, `data_test.go`, `server_test.go`, `webhook_test.go`: same; drop `liveLockInfo` and use the fake dispatcher.
- `internal/k8s/job_test.go`: add table tests for the new `ListJobs` / `DeleteJob` client calls and `JobDispatcher.ListLive` / `Stop`.

### 8. Docs

- README "Locking and crash recovery" (around line 200): rewrite. The single-tick global lock and the per-issue `agent.lock` are both gone; replace with "the leader-elected Pod scans this loop's worker Jobs each tick — those Jobs *are* the in-flight record".
- README directory tree (line 29): remove `agentloop.lock`.
- `KUBERNETES.md`: replace any mention of `/proc` or per-issue lock files with "Job status is authoritative".

## Migration / upgrade

- An in-place upgrade may find leftover `agent.lock` files on the leader's PV. They are harmless once nothing reads them — leave them; a future `cleanup` already prunes their parent meta state on terminal transitions.
- No running worker Jobs are affected: the new leader's first tick will see them via `ListLive` and reconcile them normally.

## Acceptance check

- `go test ./...` green; no `internal/lock` import remains.
- `grep -r /proc/` returns zero matches in production code (the leftover hits in `internal/loop/dispatcher_test.go` go away with the file).
- Manual: in a kind cluster, kill a worker mid-run → leader's next tick reports the issue as crashed via `ListLive`, no `agent.lock` written or read. Remove an `InProcessLabel` externally → `reconcile` flags the issue as orphan and `Stop` deletes the Job.

## Out of scope (deliberately)

- Restructuring `Inflight` into anything richer than `{Number, Job}` — that's churn.
- A second-source-of-truth cross-check between Job status and `InProcessLabel` (the loop already does this in `reconcile`; the refactor preserves it without adding new code).
