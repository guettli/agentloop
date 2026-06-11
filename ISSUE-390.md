I have sufficient context. Writing the implementation plan now.

# Implementation plan for issue #390

## Goal
Add a fast, targeted "stuck" alert that fires when a loop has visible input work (`inputs > 0`) but launches zero agents for an unexplained reason, distinguishing this from the existing 6h `IdleAlertWindow` "pushme" warning (which fires regardless of input volume). Reuse the existing `notify.Notifier`, persist counter state across restarts (so crash-loops also alert), and exclude ticks where `skipped` / `waiting` / `rateLimited` / `cooldown` already explain the zero.

## Design choices (resolves the open questions)

1. **Time-based, not tick-count.** Tick cadence varies (webhook-driven vs the safety-net poll), so a tick counter would alert wildly differently across loops. Use a duration window `StuckAlertWindow` (default `30m`) — short enough to catch a credential outage quickly without spamming during legitimately quiet hours.

2. **Persisted on disk in the loop's data dir.** A new `stuck.json` sibling of `idle.json` and `cooldown.json` under `filepath.Dir(r.IssuesDir)`. Surviving restarts is important: a crash-loop is itself a stall. In-memory state on a per-tick runner would also reset every tick (a fresh `Runner` is built each tick — see the comment at `loop.go:131-138`), making it useless.

3. **Only "unexplained" zero-starts count.** A tick is *stuck* iff after `r.stats` is fully populated:
   - `sum(inputs) > 0` (work is visible on input labels), AND
   - `started == 0`, AND
   - `started + skipped + waiting + rateLimited < sum(inputs)` (so at least one input issue had no recorded explanation — the credential-bug scenario where `startOne` returned an error after eligibility passed). This last condition is the key signal: it isolates *unexplained* zero-starts from ticks where every input was deliberately deferred.
   - Also gated on `!r.now().Before(cooldownUntil)`: if the loop is in cooldown the lack of starts is fully explained.

4. **Dedupe and recovery.** First "stuck" tick records `FirstStuckAt`. Once `now − FirstStuckAt ≥ StuckAlertWindow` and `LastNotified` is zero or older than one window, send one notification and set `LastNotified = now`. Any tick that satisfies *none* of the stuck conditions (e.g. `started > 0`, or `sum(inputs) == 0`, or every zero is explained) clears both fields so a future stall re-alerts cleanly.

5. **Message + dedupe key.**
   - Title: `[<loop>] stuck: inputs=<N> started=0 for <duration>`
   - Body: per-input-label counts, the explained-vs-unexplained breakdown (`skipped=… waiting=… rate_limited=…`), and a one-liner pointer to grep the leader Pod log for `tick loop=<name> started=0`.
   - Dedup is by time (`LastNotified`), not by a content key — there is only one "stuck" condition per loop.

## Files to change

### `clone-cache/internal/loop/stuck.go` (new)
Mirror the shape of `idle.go`:
- `stuckStateFile = "stuck.json"`, `stuckState{ FirstStuckAt, LastNotified time.Time }`.
- `readStuckState` / `writeStuckState` / `r.stuckStatePath()`.
- `r.checkStuck(ctx) error` invoked from `Runner.Run` right after `checkIdle` at `loop.go:332`. It must read `r.stats` (already populated by tick) and call `r.getCooldown()` to decide cooldown.
- The "unexplained zero" predicate is a small helper `isUnexplainedZero(stats *tickStats, inCooldown bool) (bool, totalInputs int)` so it can be unit-tested in isolation.

### `clone-cache/internal/config/config.go`
Add the new field next to `IdleAlertWindow`:
```go
const DefaultStuckAlertWindow = 30 * time.Minute
// StuckAlertWindow: stuck-loop warning. Distinct from IdleAlertWindow because
// it fires only when input labels are visible but no agent starts and no
// counter (skipped/waiting/rateLimited/cooldown) explains the zero — the
// credential-outage scenario. Defaults to DefaultStuckAlertWindow; 0 disables.
StuckAlertWindow time.Duration
```
Plus the corresponding `*string` field in `configYAML`, parser in `Load` (mirroring the `IdleAlertWindow` block at lines 187–193), a `<0` validation, and a defaults assignment.

### `clone-cache/internal/loop/loop.go`
- Add `r.checkStuck(ctx)` call after `r.checkIdle(ctx)` at line 332.
- No other changes — the counters it reads already exist.

### `clone-cache/api/config.schema.json` and `example/loop/agentloop/config.yaml`
- Add `stuckAlertWindow` to the schema next to `idleAlertWindow`.
- Add a commented example block to the config.yaml.

### `clone-cache/internal/loop/stuck_test.go` (new)
Mirror `idle_test.go`'s structure with these cases:
1. **No inputs → never stuck**: `inputs={}`, `started=0` for 2 windows → 0 alerts.
2. **Inputs present, all explained by `skipped`** → 0 alerts (the author-allowlist case).
3. **Inputs present, all explained by `waiting`** → 0 alerts (dependency wait).
4. **Inputs present, in cooldown** → 0 alerts.
5. **Unexplained zero**: inputs=3, started=0, skipped=1, waiting=1, rateLimited=0 → after the window, exactly one notification, title/body assertions.
6. **Dedup**: within the window after first alert, no re-alert; after another full window of continued stuck-ness, re-alert.
7. **Recovery clears state**: a successful start (or a tick with all-explained zeros, or `inputs={}`) resets `FirstStuckAt` and `LastNotified`.
8. **Restart-survival**: pre-write `stuck.json` with `FirstStuckAt` an hour in the past, run one tick with unexplained zero → notification fires immediately because the persisted timer crossed the window before the process restarted.
9. **Zero window disables**: `StuckAlertWindow = 0` → no state file, no alerts, even with inputs > 0 and many "unexplained" ticks.
10. **Nil notifier**: no state file persisted, no panic.
11. **Transient notify failure**: `LastNotified` not advanced, retried next tick.

### `clone-cache/internal/metrics/metrics.go`
Add `stuckAlerted int` to `tickStats` and surface it as `Stuck` in `metrics.Snapshot` + a `agentloop_tick_stuck_total` counter, parallel to `idleAlerted` / `IdleAlerted`. Bump the corresponding format string in `stats.log` and `snapshot()` in `loop/stats.go`.

## Out of scope
- No change to the existing `checkIdle` — both alerts coexist. The idle warning remains the long-horizon "is this loop alive at all" check; the new one is the short-horizon "work is queued, why is nothing dispatching" check.
- No change to `start()` error handling. Counting unexplained-zero ticks already isolates the credential-bug failure mode without changing the dispatch path.
- No GUI/CLI surface beyond the existing `/metrics` exposure and supervisor notification.

## Verification
- Unit tests above run under `go test ./internal/loop/... ./internal/config/...`.
- Manual smoke: in a local loop, break `gitcred.Install` so it returns an error, set `stuckAlertWindow: 1m`, file an issue carrying an input label, and confirm a single supervisor notification arrives ~1 minute later and is not repeated until the next window elapses; restore the credential helper and confirm the alert state clears on the next tick that successfully starts.
