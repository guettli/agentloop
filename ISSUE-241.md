## Goal

Drop the plain-Linux/cron lifecycle model. After this change, `agentloop` only runs inside a Kubernetes Pod, agents always launch through `k8s.JobDispatcher`, and the detached-subprocess + `/proc`-liveness path is gone.

## Code deletions

### `internal/agent/dispatcher.go`
- Delete the `LocalDispatcher` type and both methods. Keep the `Dispatcher` interface; rewrite its doc to drop the "two modes" framing — `internal/k8s.JobDispatcher` is now the only implementation. Remove the `lock` import if unused.

### `internal/agent/dispatcher_test.go`
- Delete the file. Both tests cover `LocalDispatcher`.

### `internal/agent/agent.go`
- Delete the package-level `Start` (the detached launch, lines 218–287) and `sealInheritedFDs` (lines 333–349). Remove the `syscall` import if it has no other users (the `SysProcAttr` use is in `Start`).
- Move the `agentloop-setup.bash` workspace-setup probe from `Start` into `Run` so the worker Pod still honours it (covered by `TestStartRunsWorkspaceSetupScript` / `…Failure`).
- Rewrite the package doc (lines 1–13): drop "started detached … like nohup". Keep the persistent-session note — sessions remain load-bearing for crash-recovery across Jobs.
- Drop the trailing "Setsid detaches…" comment in `Run` (lines 213–214); it no longer contrasts with anything.

### `internal/agent/agent_test.go`
- The two `TestStartRunsWorkspaceSetupScript…` tests must be rewritten to drive `Run` (they currently call the deleted package-level `Start`).
- Other `Start`-driven tests in this file (TestStart fixture around line 161): retarget to `Run`, or delete if they only validated the detached-launch wiring (argv + cwd) that `Run` already covers.

### `cron.go` and `contrib/agentloop-cron.sh`
- Delete both files outright.

### `main.go`
- Drop `newCronCmd()` from `newRootCmd`'s `AddCommand` list.
- The root command currently runs `runAll` with no subcommand — that path is the cron-style single-shot. Convert the root `agentloop` to require a subcommand (clear `RunE`, swap `cobra.NoArgs` semantics so it prints usage and exits non-zero when invoked bare). Delete `runAll` and `runLoop` — they have no remaining callers once `cron.go` and the root `RunE` are gone (`scheduler.go`/`daemon.go` already use their own `tickOnce` + `runLoopWithDispatcher` paths in-cluster).
- Keep `globalLockFile`/lock plumbing untouched (out of scope per the issue).

### `scheduler.go`
- In `runScheduler`, replace the `if !k8s.InCluster() { … tickForever(…, nil) }` early-return with a fail-fast: if `k8s.InCluster()` is false, return an error with a clear message (suggest `k8s.RequireInCluster()` below).
- In `schedulerDispatcherFactory`, drop the "no Job template → fall back to local dispatcher" branch (lines 200–204) and the `agent.LocalDispatcher{}` fallback on per-loop dispatcher build failure (line 214): both must return errors. A missing ConfigMap is now a hard config error.
- In `tickOnce`, delete the `if !k8s.InCluster() { return runAll(…) }` branch (lines 245–250). `tickOnce` is in-cluster-only now.
- Delete `tickForever`'s `factory dispatcherFactory` nil-tolerance comment; factory is always non-nil.
- Drop the "Outside Kubernetes it simply ticks…" paragraph from `newSchedulerCmd`'s godoc (lines 50–52).

### `daemon.go`
- Replace the two `k8s.InCluster()` branches with a single up-front guard (`k8s.RequireInCluster()`); always build `factory`, always call `tickOnce`. Delete the `runAll` call at line 156.

### `scheduler_test.go`
- Delete `TestRunSchedulerOutsideClusterFallsBackToTickLoop`. Replace with a `TestRunSchedulerOutsideClusterFailsFast` that asserts `runScheduler` returns a clear error when `KUBERNETES_SERVICE_HOST` is unset.
- Keep `TestPodIdentityFallsBackToHostname`.

### `internal/k8s/k8s.go`
- Add `RequireInCluster() error` returning a clear "must run inside Kubernetes; KUBERNETES_SERVICE_HOST is unset" error when `InCluster()` is false. Keep `InCluster()` as the underlying predicate (`NewInClusterClient` and tests still use it).

### `internal/loop/loop.go`
- Change `dispatcher()` to return `r.Dispatcher` directly. If nil, fail loudly — either return an error from `Runner.Run` up-front, or panic with a "Dispatcher is required" message. Update the `Dispatcher` field doc to reflect that `JobDispatcher` is mandatory.
- Audit the file for "detached" / "local" / "LocalDispatcher" references in comments and update them; the K8s dispatcher is the only model.

## Docs

### `README.md`
- Drop the "same binary on plain Linux hosts" framing and the entire cron-install section (the lines around 989–1015, the `contrib/agentloop-cron.sh` reference, and the "every N minutes a Cron Job" instructions around line 241).
- The README's "Locking and crash recovery" section currently describes `/proc/<pid>` liveness probing as the production mechanism (lines around 204, 325). Recast as historical context or trim down to "the Kubernetes Job's status is the lock owner" — note that the per-issue filesystem lock + `/proc` probing are the follow-up issue's territory and stay in place for now.
- Update "detached agent" references (lines 267–268, 984–986, 989–990, 1081–1082) to describe the in-cluster Job model.
- Glossary line 136 ("A small Go binary, run periodically from cron") → "Runs as a long-lived Kubernetes Deployment."

### `KUBERNETES.md`
- Drop the "agentloop runs from cron" framing in the opening (lines 11–14) and the "detached agent processes" justification for not using `CronJob`; the new reason is just "we want a long-lived leader for webhook handling and leader election."
- Update line 301 ("today's behaviour, just driven by Job listings rather than `/proc`") and line 492 ("the detached agent is what consumes CPU/RAM") to the worker-Pod model.
- Drop the `tini` zombie-reaper justification at line 47 since we no longer fork detached children — or keep it but reword (acpx is still a child process of the worker Pod and exits with it; tini is no longer required for zombie reaping).

### `AGENTS.md`
- Check for and update any cron / "plain Linux" / detached-agent references.

## Tests & verification

- `go build ./...`
- `go test ./...` — call out any other tests that touch `runAll`, `runLoop`, `LocalDispatcher`, `agent.Start`, or the `!InCluster()` paths and update them.
- `gofmt -s -w .`
- `go vet ./...`
- `golangci-lint run`

## Out of scope (do not touch)

- `runissue.go` (worker-Pod entrypoint, foreground `acpx`).
- The persistent-session model (`acpx <agent> -s <name>`).
- `internal/lock` and the per-issue filesystem lock + `/proc` liveness — these stay until the follow-up issue. Note: `lock.Live`/`lock.ProcStarttime` may become dead with `LocalDispatcher` gone; do a quick grep, and if they have no other callers, mention in the PR description but leave the removal for the follow-up so the lock cleanup is a single coherent change.
- The global single-tick lock `agentloop.lock` and its acquisition in the deleted `runAll`. Since `runAll` is removed, the global lock has no caller in this PR; the lock package and `globalLockFile` constant should be left intact (callers will return in the follow-up that re-evaluates locking).

## Risk notes

- The `agentloop-setup.bash` workspace-setup probe only exists in the deleted `Start`. If the in-cluster path needs it (worker Pod entering a fresh clone), it must be moved into `Run` — please verify against `runissue.go`'s expectations. If no production loop currently ships an `agentloop-setup.bash`, the safer alternative is to delete that probe outright (and its tests).
- `sharedinbox` and `agentloop` production loops are stated to "keep working with no config change." Both are deployed via `agentloop scheduler` or `agentloop daemon` in-cluster; confirm before merging that neither relies on `agentloop` (root) as a single-shot tick.
