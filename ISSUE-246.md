Now I have a complete picture. Writing the plan.

## Goal

Stop accumulating stale `do-not-merge` plan PRs. When an issue is closed, or has advanced past the plan stage (`loop/plan` / `loop/plan-done` no longer present), close the plan PR agentloop opened for it. Backlog gets reaped on subsequent ticks. Behaviour must be idempotent.

## Files to touch

- `internal/tracker/tracker.go` — add `ClosePR` to the `Tracker` interface + `Client` implementation.
- `internal/loop/plan.go` — add the reconcile step that scans plan PRs and closes the stale ones.
- `internal/loop/loop.go` — call the reconcile step once per `Run` (gated on `r.hasPlanPrompt()`).
- `internal/loop/loop_test.go` — extend `fakeTracker` with `ClosePR` + plan PR lookup state.
- `internal/loop/plan_test.go` — the three required scenarios + an idempotency check.

## Implementation

### 1. Tracker surface (`internal/tracker/tracker.go`)

- Add to the `Tracker` interface:
  ```go
  // ClosePR closes the pull request without merging. Used by the plan
  // flow to retire a stale do-not-merge plan PR once its issue is closed
  // or has moved past planning. Idempotent at the call site; an
  // already-closed PR should not be re-closed.
  ClosePR(ctx context.Context, number int) error
  ```
- `Client.ClosePR` forwards to `c.f.PullRequests().Close(ctx, c.owner, c.repo, number)` — mirroring `CloseIssue` added in #244.
- No need for a new `ListPRsByLabel` helper: `FindPRByBranchPrefix` already lists open PRs, but for the backlog reap we want *all* `do-not-merge` PRs (also ones whose plan branch doesn't match — unlikely but defensive). Add a focused helper instead of widening the surface:
  ```go
  // ListPlanPRs returns all open PRs carrying the given label. The plan
  // flow uses it to find PRs that may need closing once their issue has
  // moved past planning.
  ListPlanPRs(ctx context.Context, label string) ([]PR, error)
  ```
  Implement via `c.f.PullRequests().List(ctx, owner, repo, forges.ListPROpts{State: "open", Labels: []string{label}})`. Returning `[]tracker.PR` keeps the call site simple — we only need `Number`, `Head`, `HTMLURL`. SHA can be left empty (`branchSHA` isn't needed here).

### 2. Reconcile step (`internal/loop/plan.go`)

Add `reconcilePlanPRs(ctx)` that runs once per `Run`:

```go
// reconcilePlanPRs closes plan PRs that no longer need review: the
// issue closed, or it has advanced past the plan stage (no loop/plan*
// label remains). Idempotent — an already-closed PR is filtered out by
// the "open only" ListPlanPRs query, so a re-run on the next tick is a
// no-op. Each closed PR gets a short comment explaining why.
func (r *Runner) reconcilePlanPRs(ctx context.Context) error
```

Algorithm:

1. Collect every plan prompt's `InputLabel` and `OutputLabel` into a set — these are the labels that mean "still in planning". (Pulled from `r.Loop.Prompts` where `p.UpdateIssueBody` is true.) If the set is empty, return.
2. `prs, err := r.Tracker.ListPlanPRs(ctx, PlanPRLabel)`.
3. For each PR:
   - Parse the issue number from `pr.Head` via `planBranchName` reversal: branches are always `plan-issue-<N>`. If the prefix doesn't match, skip (unrelated `do-not-merge` PRs are not ours).
   - `issue, err := r.Tracker.GetIssue(ctx, n)`. On `forges.ErrNotFound`, treat as "issue deleted" — close the PR.
   - Compute `stillPlanning`: `issue.State == "open"` AND any plan label is present on `issue.Labels`.
   - If `stillPlanning`: skip. Otherwise close:
     - `CreateComment(prNumber, "agentloop: planning complete or issue closed — closing this plan PR.")`
     - `ClosePR(prNumber)`
     - Bump `r.stats.planPRsClosed` (add field to `tickStats` for visibility).
4. Errors collected with `errors.Join` so one bad PR doesn't block the others.

Idempotency: `ListPlanPRs` only returns open PRs, so a previously-closed PR is naturally filtered. No state needs to be persisted.

Branch deletion is **out of scope** for the first cut (the issue says "optionally") — keeps the reconcile to forge calls already proven safe.

### 3. Wire into the tick (`internal/loop/loop.go`)

In `Runner.Run`, after `notifySupervisor` and before `checkCIWorkflows`, add:

```go
if r.hasPlanPrompt() {
    if err := r.reconcilePlanPRs(ctx); err != nil {
        errs = append(errs, fmt.Errorf("reconcile plan PRs: %w", err))
    }
}
```

Placed after the prompts run so any plan PR just opened in the same tick stays open (its label is still `loop/plan` or `loop/plan-done` — the gate would keep it anyway, but ordering avoids a confusing race).

### 4. Fake & tests

- `fakeTracker` in `internal/loop/loop_test.go`:
  - Add `closedPRs []int` and `planPRs []tracker.PR` (or compute from existing `prsByPrefix`).
  - Implement `ClosePR` (record number, flip stored PR state to "closed").
  - Implement `ListPlanPRs` (return the open ones carrying `PlanPRLabel`; build from the existing PR-tracking maps — `CreatePR` already records labels via `tracker.CreatePROpts`).
- `internal/loop/plan_test.go`, three new tests on a runner with one plan prompt:
  - `TestReconcilePlanPRs_ClosesWhenIssueClosed`: seed an issue in state `"closed"` with `loop/plan-done`, plus a plan PR on `plan-issue-N`. After `Run`, assert PR closed + comment created.
  - `TestReconcilePlanPRs_ClosesWhenAdvancedToCode`: seed an open issue with `loop/code` only (no plan labels), plus a plan PR. Assert PR closed.
  - `TestReconcilePlanPRs_LeavesActivePlanPROpen`: seed an open issue with `loop/plan`, plus a plan PR. Assert PR untouched.
  - `TestReconcilePlanPRs_Idempotent`: run `Run` twice on the closed-issue scenario; assert exactly one `ClosePR` and one comment recorded (the second pass sees no open plan PRs).

## Notes / decisions

- **What counts as "past planning"** = no plan-prompt `InputLabel` and no plan-prompt `OutputLabel` on the issue. Issue closed also counts. We deliberately do NOT key off "any other `loop/*` label is present" — that would mis-fire if a user manually relabels.
- **Comment wording**: single sentence, no decoration, matches the existing `closeMergedIssue` voice.
- **No new config knob.** This is repairing a leak; gating it behind a flag would defeat the backlog-reap requirement.
- **No branch deletion** in v1 — adds a second forge call per close and isn't required by the issue. Easy follow-up if desired.
