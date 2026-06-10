Implementation plan for #295 ready — writing it now.

## Goal

Add a periodic pass that re-evaluates `NeedSupervisor` issues, automatically returns them to their prior loop/* label when the original blocking condition has demonstrably cleared, and leaves all other reasons parked for a human. Bound retries so a flapping condition cannot ping-pong forever.

## Design overview

Today `fail()` is the single escalation point: it preserves the issue's loop/* label and adds `SupervisorLabel`. There is no record of *why* the escalation happened, so any later re-evaluation would have to re-derive the cause from comment text — fragile. The plan is to (1) capture a structured **reason** at every `fail()` site, (2) add a new `recoverSupervisor` pass that runs once per tick, and (3) bound it with a per-issue retry counter.

## Concrete changes

### 1. Persist the escalation reason at every `fail()` site

**File:** `internal/loop/loop.go` (and `internal/loop/locks.go` for the key constants)

- Add new meta key constants in `locks.go`:
  - `supervisorReasonKey = "supervisor-reason"` — stores one of the values below.
  - `supervisorRecoveriesKey = "supervisor-recoveries"` — bounded retry counter, **not** reset by `cleanup` (intentionally accumulates across recoveries so a flapping issue eventually parks).
- Define a small set of reason constants in a new `internal/loop/recover.go`:
  - `reasonMergeConflict` — set by `pollAutoMerge`'s `MergeableNo` / persistent-`MergeableUnknown` budget-exhaustion path (`automerge.go:265,289` via `conflictFixAttemptsKey`).
  - `reasonCIFailure` — set by `relaunchForCIFix` budget-exhaustion (`loop.go:1735`) and by the no-session escalation (`loop.go:1728`).
  - `reasonCIPendingTimeout` — set by `handleCIPendingTick` (`loop.go:1669`).
  - All other call sites pass `reasonUnknown` (or simply omit and leave the key unset) — they stay parked.
- Change `fail`'s signature from `fail(ctx, issue, note)` to `fail(ctx, issue, reason, note)`. Every call site (14 sites grepped) is updated to pass an explicit reason; this forces the author of any future `fail()` to think about recoverability.
- Inside `fail`: write `supervisorReasonKey = reason` before `SetLabels`, so the recovery pass can always read it.
- `cleanup` continues to **not** delete `supervisorReasonKey` directly — it is cleared by the new recovery pass and by `clearStaleSupervisorMarks` (extended to also clear the reason key when the issue is no longer in `SupervisorLabel`, mirroring the existing `supervisorNotifiedKey` logic in `notify.go:82`).

### 2. Add `recoverSupervisor` pass

**New file:** `internal/loop/recover.go`

- New method `(*Runner).recoverSupervisor(ctx)`:
  1. `ListIssuesByLabel(ctx, SupervisorLabel, false)`.
  2. For each issue, read `supervisorReasonKey`. If missing or `reasonUnknown` → skip.
  3. Read `supervisorRecoveriesKey`. If `>= r.Loop.Config.MaxAutoRecoveries` (new config field, default e.g. `2`) → skip and log once via a new `r.stats.supervisorRecoveryExhausted` counter (bounded by a separate `recovery-exhausted-logged` meta marker to avoid spam — same pattern as `supervisorNotifiedKey`).
  4. Dispatch on the reason:
     - **`reasonMergeConflict`**: `FindPRByBranchPrefix` → `GetPR`. Recoverable iff `detail.Mergeability == MergeableYes`. (`MergeableUnknown` is *not* a recovery signal — we only undo when the forge has affirmatively recomputed.)
     - **`reasonCIFailure` / `reasonCIPendingTimeout`**: `FindPRByBranchPrefix` → `GetCIStatus`. Recoverable iff `CIStatusSuccess`.
  5. If recoverable: locate the preserved loop/* label on the issue (it is the only loop/* label present besides `SupervisorLabel`, by `fail`'s contract). Call `Tracker.SetLabels` with `withLoopLabel(issue, preserved)` to drop `SupervisorLabel`. Increment `supervisorRecoveriesKey`. Delete `supervisorReasonKey` and `supervisorNotifiedKey` (so a future re-escalation re-notifies). Post a comment: `"agentloop: auto-recover — <reason> appears resolved (<evidence>); returning to <preserved>."` Bump `r.stats.supervisorRecovered`.
  6. Per-issue errors are collected and joined; one failing issue does not block the rest (mirrors `notifySupervisor`).
- Wire into `Run` in `loop.go` between `notifySupervisor` and `checkCIWorkflows` (around `loop.go:265`): run after notify so a freshly-escalated issue this tick gets one notification before being auto-recovered on a later tick — never both in the same tick.

### 3. Bounded retry & config

**File:** `internal/config/loop.go`

- Add `MaxAutoRecoveries int` to the `Loop` config (default `2` via the existing `defaults.go` helper). `0` disables the recovery pass entirely (back-compat for anyone who explicitly opts out). Document next to `RateLimitWindow` / `RateLimitMax`.

### 4. Tick stats & metrics

**Files:** `internal/loop/stats.go`, `internal/metrics/metrics.go`

- Add `supervisorRecovered int` and `supervisorRecoveryExhausted int` to `tickStats`; include in `log()` (`stats.go:162`) and in `snapshot()` (`stats.go:180`).
- Add matching `SupervisorRecovered` / `SupervisorRecoveryExhausted` fields to `metrics.Snapshot` and the Prometheus registry — mirror the existing `SupervisorNotified` plumbing.

### 5. Tests

**New file:** `internal/loop/recover_test.go`. Use the existing stub `tracker.Tracker` / `agent.Dispatcher` patterns from `automerge_test.go` and `notify_test.go`.

- `TestRecoverSupervisor_MergeConflictCleared`: seed an issue with `SupervisorLabel + p.OutputLabel`, `supervisorReasonKey = reasonMergeConflict`; stub `GetPR` to return `MergeableYes`. Assert label set becomes `p.OutputLabel` (no `SupervisorLabel`), recoveries counter is `1`, `supervisorReasonKey` is deleted, a comment was posted, `stats.supervisorRecovered == 1`.
- `TestRecoverSupervisor_CIGreenRecovers`: same shape with `reasonCIFailure` and `GetCIStatus → CIStatusSuccess`.
- `TestRecoverSupervisor_CIStillFailingNoRecovery`: `GetCIStatus → CIStatusFailure` → labels untouched, no comment.
- `TestRecoverSupervisor_MergeableUnknownNoRecovery`: forge returns `MergeableUnknown` → no recovery (asymmetric with the failure path — we only recover on affirmative resolution).
- `TestRecoverSupervisor_UnknownReasonStaysParked`: `supervisorReasonKey` missing → no tracker writes at all.
- `TestRecoverSupervisor_BoundedRetry`: `supervisorRecoveriesKey = MaxAutoRecoveries` → skipped, `stats.supervisorRecoveryExhausted == 1`.
- `TestRecoverSupervisor_RecoveryCounterPersistsAcrossRecoveries`: invoke `fail` → recover → `fail` again; counter is `2` after the second recovery (asserts `cleanup` does not reset it).
- `TestFailWritesReason`: invoke `fail(ctx, issue, reasonCIFailure, …)` and assert `supervisorReasonKey` is `"ci-failure"` on disk.
- Extend `notify_test.go` to assert `clearStaleSupervisorMarks` also clears `supervisorReasonKey` when the label is gone.

### 6. Out of scope (explicitly)

- No new tracker capability is needed — `FindPRByBranchPrefix`, `GetPR`, `GetCIStatus` already exist.
- No change to `pollAutoMerge` / `pollCIGateOne` / `relaunchForCIFix` logic itself — they continue to escalate the same way; only the `fail()` call now carries a reason.
- We do not re-derive reasons from historical comment text for issues escalated before this change ships; pre-existing parked issues without `supervisorReasonKey` simply stay parked (which matches the "unknown reason stays parked" acceptance criterion). The README/AGENTS note should mention this one-shot grace period.

## Acceptance-criteria mapping

| Criterion | Covered by |
|---|---|
| Conflict-cleared auto-recover | `recoverSupervisor` + `TestRecoverSupervisor_MergeConflictCleared` |
| Bounded + logged + counted | `MaxAutoRecoveries`, `supervisorRecoveriesKey`, `stats.supervisorRecovered{,Exhausted}` |
| Unknown reason stays parked | reason-dispatch default + `TestRecoverSupervisor_UnknownReasonStaysParked` |
| Test coverage of all four cases | new `recover_test.go` |
