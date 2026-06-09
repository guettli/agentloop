Now I have enough context to write the plan.

---

# ISSUE-223 Plan: CI-gate watchdog for PRs stuck pending

## Goal
A code-flow issue parked in `loop/code-ci-pending` waits indefinitely if the PR's CI never reports a conclusion (workflow misconfigured, runner stuck, required check never queued). Add a watchdog: when CI stays `pending` longer than a configurable timeout, escalate the issue to `NeedSupervisor` with an explanatory comment so a human gets a clear signal instead of silent stalling.

## Behaviour summary
- New per-prompt knob `ciPendingTimeout` (front-matter, Go `time.Duration`). Default **30m**. `0` disables the watchdog (current "wait forever" behaviour).
- Only consulted when `ciGateLabel` is set on the prompt.
- The watchdog measures **continuous time the issue has been parked in `ciGateLabel` with CI still pending**. Any non-pending observation (success/failure) clears the timer, so transient pending periods do not accumulate.
- On timeout, escalate via the existing `fail()` path (sets `NeedSupervisor`, posts a comment, releases lock). No retry, no half-state — the supervisor decides whether to re-trigger the workflow, edit CI config, or close the PR.

## Changes

### 1. Config — `internal/config/prompt.go`
- Add `DefaultCIPendingTimeout = 30 * time.Minute` next to `DefaultMaxCIFixes` (loop_test.go:202-area).
- Add `CIPendingTimeout time.Duration` to the `Prompt` struct (doc comment: "Only consulted when CIGateLabel is set. Zero disables the watchdog; `pollCIGates` then waits indefinitely for CI to report.").
- Add `CIPendingTimeout *string` to `frontMatter` with yaml tag `ciPendingTimeout`.
- In `parsePrompt`: default `p.CIPendingTimeout = DefaultCIPendingTimeout`; if `fm.CIPendingTimeout != nil`, parse via `time.ParseDuration` and surface a wrapped error on parse failure.
- In `validate()`: reject `CIPendingTimeout < 0`; if `CIPendingTimeout > 0` while `CIGateLabel == ""`, return an error (`"ciPendingTimeout requires ciGateLabel to be set"`).

### 2. Per-issue meta key — `internal/loop/locks.go`
Add `const ciPendingSinceKey = "ci-pending-since"` storing an RFC3339 timestamp of when the current "CI is pending" streak began. Documented as: cleared whenever CI reports a non-pending status, and cleared by `cleanup` on terminal transitions.

### 3. Watchdog logic — `internal/loop/loop.go` `pollCIGateOne`
Modify the `tracker.CIStatusPending` branch (around loop.go:1360):

```
case tracker.CIStatusPending:
    if p.CIPendingTimeout <= 0 {
        return nil
    }
    st := r.store(issue.Number)
    since, ok, err := readCIPendingSince(st)
    if err != nil {
        return err
    }
    if !ok {
        return st.Set(ciPendingSinceKey, r.now().UTC().Format(time.RFC3339))
    }
    if r.now().Sub(since) < p.CIPendingTimeout {
        return nil
    }
    return r.fail(ctx, issue, fmt.Sprintf(
        "agentloop: CI on PR #%d has stayed pending for %s (timeout %s). "+
            "The workflow may be misconfigured, the runner stuck, or no required check has been queued. Escalating.",
        pr.Number, r.now().Sub(since).Truncate(time.Second), p.CIPendingTimeout))
```

And in the `CIStatusSuccess` / `CIStatusFailure` branches: `_ = st.Delete(ciPendingSinceKey)` before delegating to `handleCIPass` / `relaunchForCIFix`, so a flaky pending→pass or pending→fail→fix cycle does not leave a stale start timestamp around.

Also clear `ciPendingSinceKey` in `cleanup()` (loop.go:1296) alongside the other per-issue keys, so a fresh CI gate after a route handoff starts with a clean slate.

Add a small helper `readCIPendingSince(st *store.Store) (time.Time, bool, error)` next to `readCIFixCount` (~loop.go:1212) that handles missing key, parse error, and returns the parsed time.

### 4. Stats — `internal/loop/stats.go`
Add `ciPendingTimedOut` counter (next to `ciHeld`), incremented in the timeout branch above. Wire it into wherever `ciHeld` / `ciFailed` are surfaced (Web UI / log line on shutdown — find via grep on `ciHeld`).

### 5. Default prompt — `internal/config/defaults/code.md`
No change to behaviour for users on defaults: the 30m timeout applies by default. Update the body paragraph (line 31-37) to mention: "If CI never reports within 30 minutes (configurable via `ciPendingTimeout`), agentloop escalates the issue to a supervisor."

### 6. Documentation — `README.md`
- In the "CI gate" section (line ~432, ~639, ~661): document `ciPendingTimeout`, its default, the `0`-disables semantics, and that the watchdog only fires while CI status is reported as `pending`.
- In the per-prompt knob table if one exists.

### 7. Tests — `internal/loop/loop_test.go`
Mirror the existing `TestCIGatePendingWaits` (loop_test.go:1823) pattern:

- `TestCIGatePendingWatchdogStartsTimer`: first pending observation writes `ciPendingSinceKey` and leaves the issue in `ciGateLabel` (no escalation).
- `TestCIGatePendingWatchdogWaitsUntilTimeout`: timer present, `now()` < since+timeout → still parked, no comment, no `NeedSupervisor`.
- `TestCIGatePendingWatchdogEscalates`: timer present, `now()` ≥ since+timeout → `NeedSupervisor` set, comment posted, lock released, `ciGateLabel` preserved (matches `fail()` semantics).
- `TestCIGatePendingWatchdogDisabled`: `CIPendingTimeout = 0` keeps current wait-forever behaviour even past a large clock advance.
- `TestCIGatePendingTimerClearedOnNonPending`: pending → set timer → CI flips to success → timer key deleted, issue advances to OutputLabel.
- `TestCIGatePendingTimerClearedOnFailure`: pending → set timer → CI fails → timer key deleted (so a later CI-fix-then-pending streak starts fresh).

Use the existing fake tracker (`f.add`, `f.setCIStatus`) and `r.now` override pattern visible in nearby tests.

### 8. Config tests — `internal/config/prompt_test.go`
- Parses a valid `ciPendingTimeout: 1h` value.
- Defaults to 30m when omitted.
- Rejects `ciPendingTimeout: 5m` when `ciGateLabel` is empty.
- Rejects negative durations and unparsable strings.

## Non-goals / explicit "won't do"
- **No PR comment instead of escalation.** The issue offers comment-and/or-escalate, but escalating to `NeedSupervisor` is the only useful terminal signal here — a comment on the issue without changing state would still let the loop poll forever. Keep the design single-path: timeout ⇒ `fail()`.
- **No per-issue override.** Timeout is per-prompt only; per-issue knobs would require a new label or YAML body, which is out of scope.
- **No retry of the watchdog.** The escalation is terminal; the supervisor un-escalates manually if they want to give CI more time.
- **No special handling for `tracker.CIStatusPending` returned by an empty-checks PR** vs. a truly stuck workflow — both look the same from the loop's vantage point, and the supervisor can distinguish on inspection.

## Risk / rollout
- Behaviour change for existing deployments: issues that previously waited forever will now escalate after 30m by default. This is the stated intent of the issue, but call it out in the README changelog/migration note. Users who want the old behaviour set `ciPendingTimeout: 0` in their prompt front-matter.
- The watchdog reuses `fail()`, which already preserves `ciGateLabel` alongside `NeedSupervisor` (see loop.go:1323 `pollCIGates` skip) — no risk of an escalated issue being re-picked-up by the gate poll.
