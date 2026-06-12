## Context

The maintainer asked for a focused plan around option E (persistent DB mirror). Code archaeology shows that the bulk of E **already shipped under issue #329** (commit `82130b2 feat: persistent SQLite forge mirror (#329)`). The pieces in place:

- `internal/forgemirror/` — full SQLite schema (`schema_v1.sql` … `schema_v4.sql`), `Mirror.Open`, `Reconciler`, `ColdSync`, `ResyncLists`, dirty-queue, ETag store, metrics adapter, write-through, `Compact`. Recent follow-ups (#388, #347, #355, #394, #395, #396) tightened mergeability, empty-list handling, metrics labels, and dead-table cleanup.
- `internal/tracker/CachedClient` — `Tracker` decorator that serves reads from the mirror and forwards writes to the forge.
- `mirrors.go` — per-loop `mirrorRegistry`: opens `<DataDir>/<loop-name>/forge.db`, runs `ColdSync` once, starts a `Reconciler` goroutine, and hands out `tracker.CachedClient` instances. Hourly `RunResyncLoop` re-lists every watched label as a dropped-webhook backstop.
- `daemon.go:94` — daemon mode constructs the registry and routes webhook deliveries through `markDirty` (resource-key invalidation, never payload decoding).
- One DB per loop, WAL mode, `modernc.org/sqlite` driver (no cgo).

What this plan needs to close, then, is **not "build a mirror"** — it is the remaining gap that keeps #317 from being declared done.

## The remaining gap

`runLoopWithDispatcher` (`scheduler.go:272`) accepts a `*mirrorRegistry` but the Kubernetes-leader scheduler path passes `nil` (`scheduler.go:284`: `if mirrors != nil { … } else { tracker.New(…) }`). Concretely:

- **`agentloop daemon`** (single-process, used for local + non-K8s ops): mirror is wired in. ✅
- **`agentloop scheduler`** (in-cluster leader election, the production deployment in `KUBERNETES.md`): mirror is NOT wired in — every tick still goes straight to the forge through a bare `tracker.New(…)`.

So the production deployment, which is the hottest call source, is the only one still issuing the redundant API requests the original issue complained about. Closing #317 means giving the scheduler path the same mirror infrastructure the daemon already enjoys.

The webhook receiver is also daemon-bound: in scheduler mode, webhook deliveries reach the `webui` Pod (which today doesn't run inside the scheduler), so cache-invalidation has no obvious in-cluster routing yet. That's the second sub-task.

## Scope

In:
1. Make `mirrorRegistry` usable from `scheduler` mode (lifetime, ownership, DB path on PV).
2. Route webhook deliveries to the scheduler leader so `MarkDirty` keeps the mirror current.
3. Make the mirror's degraded ("passthrough") mode operationally visible.
4. Documentation + a small acceptance test that proves a tick reads from the mirror, not the live forge.

Out (explicitly):
- Anything beyond the five mirrored entities (issues, PRs, comments, label events, CI status). Branches/code review threads remain out, as in #329.
- A second mirror backend (Postgres etc.). One DB per loop, SQLite, no abstraction layer.
- Replacing direct forge writes. Writes still go via `tracker` and update the mirror via the existing write-through.
- Re-litigating alternatives A–H — those were decided in the previous round.

## Plan

### 1. Lift the mirror registry into scheduler mode

Files: `scheduler.go`, `mirrors.go`, `daemon.go`.

- Move `mirrorRegistry` construction out of `daemon.go` and into `runScheduler` so both entrypoints share it. `daemon.go` keeps its current call; `runScheduler` adds the equivalent, scoped to the leadership context (when leadership is lost, `Close()` runs, the Reconciler goroutines stop, the DB handles are released — the next leader opens its own).
- Pass `Mirrors` through `schedulerOpts` (the field already exists at `scheduler.go:114` but no path sets it).
- DB location: keep `<DataDir>/<loop-name>/forge.db`. The K8s manifest in `KUBERNETES.md` already mounts a PVC at `--loop-data`; the mirror lives there with no manifest change. Document explicitly that the PVC must be `ReadWriteOnce` (single leader holds the WAL) and survives leader handover, since lease changes do not delete the PV.
- `ColdSync` runs once per loop per process lifetime — same as today. After leader churn the new leader's `ColdSync` will re-fetch list state, which is acceptable.
- Open question for the reviewer: should leadership loss trigger a graceful `mirror.Close()` (current `defer mirrors.Close()` only fires on process exit)? Recommendation: yes — call `Close()` in `OnStoppedLeading` (`scheduler.go:148`) so the old leader releases SQLite locks before a peer opens the DB on the same PV.

### 2. Route webhooks to the scheduler leader

The scheduler binary doesn't currently bind an HTTP port. Two viable paths; pick one in the PR after a short discussion:

- **(a) Add a webhook listener to the scheduler binary** — bind `--webhook-addr` (default `:8080`), reuse the `webhook` package, call `mirrors.mirrorFor(loop).MarkDirty(key)` exactly as `daemon.go:106` does. Forge webhook auto-install via `tracker.EnsureWebhook` (`mirrors.go:118`) already publishes the right URL. Simplest; ships the same code path the daemon uses.
- **(b) Keep webhook receipt in the existing `webui` deployment** and have it write `MarkDirty` events into a small queue the scheduler drains (e.g. a per-loop file under `<DataDir>/<loop-name>/dirty-inbox/`, drained on Reconciler tick). Decouples HTTP exposure from leadership but adds a queue.

Recommendation: **(a)**. The leader is the only entity that holds the open mirror, so co-locating webhook receipt avoids a second coordination problem. Non-leaders can return 503 + Retry-After; forges retry deliveries. The 1-hour `RunResyncLoop` is the safety net during failover.

### 3. Mirror health visibility

The mirror falls back to passthrough on any open error (`mirrors.go:154-157`) and logs once. Two improvements:

- Expose a `forgemirror_mode{loop="…",mode="cached|passthrough"}` gauge so `/metrics` shows when a loop has silently degraded.
- In `cluster_status.go` / the `agentloop cluster-status` CLI, surface the same field per loop so operators see passthrough mode without scraping logs.

Tiny change; high operational value.

### 4. Tests

Touched files: `mirrors_test.go`, `scheduler_test.go` (new), `internal/forgemirror/*_test.go` (already extensive).

- Add `scheduler_test.go::TestSchedulerUsesMirror` — exercise `runScheduler` with an in-memory fake `Dispatcher` and a fake forge client; assert that two consecutive ticks issue at most one `ListIssuesByLabel` per watched label (the second served from the mirror).
- Extend `mirrors_test.go` for the leadership-loss path: open a registry, close it, re-open against the same DB dir, confirm no schema migration is run twice and ColdSync re-seeds without resurrection of closed issues.
- The webhook scheduler-mode listener (if option 2a is chosen) gets a handler test mirroring `internal/webhook/webhook_test.go`.

### 5. Docs

- Update `KUBERNETES.md` to call out the new `--webhook-addr` flag (option 2a) and the PVC requirement for the mirror DB.
- Add a short "Forge mirror" section to `AGENTS.md` / the top-level `README.md` linking to `ISSUE-329.md` (which already documents the schema) and stating the operational expectation that production reads never hit the forge.

## Migration / rollout

- No schema migration is needed for existing daemon-mode installs — they already run the mirror.
- For existing scheduler-mode installs: on first leader start with the new binary, the mirror DB is created and ColdSync seeds it from the live forge. Subsequent ticks read from the mirror. No flag flip required; the mirror is on by default, with passthrough as the safety net.
- Add a `--no-mirror` opt-out flag on `scheduler` and `daemon` for the rare operator who hits an unexpected SQLite issue and wants to roll back without redeploying an older image.

## Verification

- Run an in-cluster install against a busy repo for 24 h. Compare forge API request counts in the before/after windows using the existing `forgemirror_reconcile_total` and tracker counters. Expectation: a >5× reduction in `GET /repos/.../issues` and `GET /repos/.../pulls/N` between webhooks.
- Inspect `forgemirror_mode` — should report `cached` for every loop after the first tick.
- Pull the mirror DB off the PV (`sqlite3 forge.db ".tables"`) and confirm `issues`, `prs`, `comments`, `label_events`, `ci` are populated and the `dirty_queue` drains to empty within a few seconds of a webhook delivery.

## Risks

- **Two leaders, one DB.** If lease handover overlaps with the old leader still holding the WAL, SQLite's busy-timeout (5 s) may bounce the new leader. Mitigation: `Close()` on `OnStoppedLeading` (item 1) plus PVC `ReadWriteOnce` (manifest-enforced single attach).
- **Webhook receipt before leadership.** A non-leader Pod that receives a webhook can only reply 503; the forge retries. Worst case the 1-hour `RunResyncLoop` catches the missed hint. Acceptable.
- **Passthrough silently masks bugs.** Mitigation: item 3 (visible gauge + cluster-status surfacing).

## Open questions for reviewers

1. Webhook routing — 2(a) leader binds HTTP, or 2(b) inbox queue?
2. `--no-mirror` opt-out: ship it, or trust the passthrough fallback?
3. Should `OnStoppedLeading` close the mirror, or is process-exit closure sufficient given the typical `terminationGracePeriodSeconds`?
