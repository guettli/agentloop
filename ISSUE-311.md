I have enough understanding to write the plan.

## Goal

Add a new tick-level reconciler `reconcileCodePRs` that closes orphaned **code** PRs whose owning issue is closed/deleted, mirroring the existing `reconcilePlanPRs` flow for plan PRs. PR #283 is the motivating instance.

## Scope of "orphaned"

A code PR (head branch matches `issue-<N>-…`, no `PlanPRLabel`) is reaped iff:
- The issue with number `<N>` does not exist (`forges.ErrNotFound`), or
- The issue exists but is **closed**.

Any other state — open + active loop label, open + `NeedSupervisor`, open + unusual label set — is **left untouched**. This keeps the change minimal and matches the acceptance criteria literally (issue-closed reaped; issue-open active untouched; no-matching-issue reaped). Healing conflicts under `NeedSupervisor` is explicitly out of scope (tracked in #294).

## Changes

### 1. Tracker interface and Client

`internal/tracker/tracker.go`

- Add `ListOpenPRs(ctx) ([]PR, error)` to the `Tracker` interface and implement on `Client` as `c.f.PullRequests().List(ctx, c.owner, c.repo, forges.ListPROpts{State: "open"})`. Returned `PR` carries `Number`, `Head`, `HTMLURL`, plus the PR's label set (extend the existing `PR` struct with `Labels []string` and populate it in both `ListOpenPRs` and `ListPRsByLabel` — the latter already has it on the forge response). Needed so the reconciler can filter out `PlanPRLabel` PRs without an extra round-trip per PR.
- Add `DeleteBranch(ctx, name string) error` to the `Tracker` interface and implement on `Client` as `c.f.Branches().Delete(ctx, c.owner, c.repo, name)`. Tolerate `forges.ErrNotFound` (branch already gone or PR from a fork).

### 2. Reconciler

New file `internal/loop/codepr.go`:

```go
const codePRClosedComment = "agentloop: owning issue closed or missing — closing this orphan code PR."

// issueFromCodeBranch parses N from an "issue-<N>-..." or "issue-<N>" branch.
// The "issue-" prefix excludes "plan-issue-<N>" naturally.
func issueFromCodeBranch(branch string) (int, bool) { ... }

// reconcileCodePRs closes code PRs whose owning issue is closed or gone.
// Idempotent: ListOpenPRs filters closed PRs out, so a previously-reaped PR
// is not re-touched. Skips PRs labelled PlanPRLabel (owned by reconcilePlanPRs)
// and PRs whose head branch doesn't parse as "issue-<N>-..." (untouched).
func (r *Runner) reconcileCodePRs(ctx context.Context) error {
    prs, err := r.Tracker.ListOpenPRs(ctx)
    ...
    for _, pr := range prs {
        if containsLabel(pr.Labels, PlanPRLabel) { continue }
        n, ok := issueFromCodeBranch(pr.Head)
        if !ok { continue }
        if err := r.maybeReapCodePR(ctx, pr, n); err != nil { ... }
    }
    return errors.Join(errs...)
}

func (r *Runner) maybeReapCodePR(ctx context.Context, pr tracker.PR, n int) error {
    issue, err := r.Tracker.GetIssue(ctx, n)
    switch {
    case errors.Is(err, forges.ErrNotFound):
        return r.closeCodePR(ctx, pr) // orphan
    case err != nil:
        return err
    case issue.State == "closed":
        return r.closeCodePR(ctx, pr) // superseded / closed
    }
    return nil // open issue: untouched, regardless of labels
}

func (r *Runner) closeCodePR(ctx context.Context, pr tracker.PR) error {
    // comment is best-effort, close is mandatory, branch delete is best-effort
    _ = r.Tracker.CreateComment(ctx, pr.Number, codePRClosedComment)
    if err := r.Tracker.ClosePR(ctx, pr.Number); err != nil { return err }
    if err := r.Tracker.DeleteBranch(ctx, pr.Head); err != nil &&
        !errors.Is(err, forges.ErrNotFound) {
        log.Printf("code PR #%d: delete branch %q: %v", pr.Number, pr.Head, err)
    }
    r.stats.codePRsReaped++
    return nil
}
```

Mirror `reconcilePlanPRs` patterns: comment is best-effort with logged error, close is the mandatory action, branch deletion is best-effort and `ErrNotFound`-tolerant so a fork PR or already-deleted branch doesn't keep the orphan open forever.

### 3. Wire into the tick

`internal/loop/loop.go` `Run()`, immediately after the existing `reconcilePlanPRs` call (~line 278):

```go
if err := r.reconcileCodePRs(ctx); err != nil {
    errs = append(errs, fmt.Errorf("reconcile code PRs: %w", err))
}
```

Run unconditionally — every loop has code-emitting prompts in practice and the reconciler is a no-op when there are no orphans.

### 4. Stats

`internal/loop/stats.go`: add `codePRsReaped int`, format key `code_prs_reaped=%d` in `log()`, and surface in `snapshot()` so it shows up in `/metrics`.

### 5. Tests

`internal/loop/codepr_test.go` covering the three acceptance cases plus the safety filters. Reuse the existing fake tracker pattern from `plan_test.go`/`loop_test.go`; extend it with `ListOpenPRs` and `DeleteBranch` recorders.

- **issue-closed reaped**: open code PR on branch `issue-42-foo`, fake `GetIssue(42)` returns `State="closed"`. Assert `ClosePR(prNum)` and `DeleteBranch("issue-42-foo")` were called, `CreateComment(prNum, ...)` was called with the orphan message, and `stats.codePRsReaped == 1`.
- **issue-missing reaped**: same setup but `GetIssue(42)` returns `forges.ErrNotFound`. Same assertions.
- **issue-open-active untouched**: `GetIssue(42)` returns `State="open"`, label `loop/code-ci-pending`. Assert no Close/Delete/Comment calls.
- **issue-open-escalated untouched**: `GetIssue(42)` returns `State="open"`, label `NeedSupervisor`. Assert no Close/Delete/Comment calls (PR left for human under the #294 plan).
- **plan PR untouched**: PR carries `PlanPRLabel`, head `plan-issue-42`. Assert no Close call from `reconcileCodePRs` (plan reconciler owns it).
- **non-issue-prefixed branch untouched**: PR on `feature/foo`, `GetIssue` is never called (the parse short-circuits) and PR is not closed. Asserts we don't touch unrelated PRs (e.g. dependabot, manual contributions).
- **branch delete tolerated when 404**: `DeleteBranch` returns `forges.ErrNotFound`. Assert reap still counts as success and the error is not propagated.
- **issueFromCodeBranch unit table-test**: `issue-246-close-stale-plan-prs` → (246, true); `issue-246` → (246, true); `plan-issue-246` → (0, false); `feature/x` → (0, false); `issue-` → (0, false); `issue-abc-foo` → (0, false).

### 6. Live cleanup of PR #283

Once this merges, the next leader tick on `guettli/agentloop` will pick up PR #283 (its head is `issue-246-close-stale-plan-prs`, issue #246 is closed), close it, comment, and delete the branch — no manual action required. The PR description should note this expected automatic effect so reviewers can verify it post-merge.

## Out of scope (deferred)

- Healing the merge conflict on an escalated-but-open code PR. Tracked in #294 and depends on running the conflict-fix path outside `pollAutoMerge`. This plan deliberately leaves `NeedSupervisor` PRs alone so #294 can later opt them into the heal path without conflicting with reap.
- Cleaning up the per-issue meta/clone directory for reaped orphans. Those dirs are tiny, may have already been pruned by `cleanup()` on the original close, and tearing them down here would couple this reconciler to the workspace layout. Keep this reconciler tracker-only.
