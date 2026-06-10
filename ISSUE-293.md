## Scope and approach

Implement stacked PRs in two layers, both landing in this single PR but cleanly separated by commit:

- **Layer A (merge-ordering + retarget)** — additive, no agent-prompt changes; preserves the current "block B from *starting* until A is closed" gate. This alone covers acceptance criteria for merge-ordering and retargeting.
- **Layer B (stacked branching at PR-creation)** — relaxes the start-gate so B can be worked on while A is still open, and threads a dependency-aware base branch into the agent's prompt.

If review feedback prefers staging, Layer A is shippable alone (the existing gate ensures B never starts with an open A, so PR-target stacking is moot until then). Default plan: ship both.

## Tracker interface

`internal/tracker/tracker.go`

- Add `UpdatePRBase(ctx context.Context, number int, baseBranch string) error` to the `Tracker` interface. Implement against the existing forge library (the same forge.PullRequest update path that backs `UpdatePRBody` — both GitHub and Gitea/Forgejo support edit-PR `base`).
- Extend `tracker.PR` with `Base string` (head is already there) so `FindPRByBranchPrefix` returns enough state for the dependency lookups without a second `GetPR` round-trip. Backfill in the GitHub/Gitea/GitLab clients.
- Add `FindPRByHeadBranch(ctx, headBranch string) (*PRDetail, error)` — a single-PR lookup keyed by exact head branch name. Used to resolve B's `detail.Base` ("issue-A-…") back to a parent PR detail without scanning all open PRs. Prefer the existing list-by-head forge call rather than full re-enumeration.

Add corresponding methods to the test fake at `internal/loop/automerge_test.go` (`fakeTracker`) and any other test fakes that satisfy `Tracker`.

## Dependency-PR resolution helpers

`internal/loop/dependencies.go`

- New `r.dependencyPRs(ctx, issue) ([]depPR, error)` where `depPR` carries `{IssueNumber, PR *tracker.PR, Detail *tracker.PRDetail, IssueClosed bool}`. For each number returned by `parseDependencies`:
  - `GetIssue` — if not found, mark unresolved (treat as unmet, same as today).
  - `FindPRByBranchPrefix("issue-N-")` — if nil and issue is closed, parent is fully done (no stacking, no blocking).
  - If a PR exists, `GetPR` to fill Detail.
- New `r.transitiveParentChain(ctx, issue, maxDepth=10) ([]int, error)` — used by the stacking path to detect cycles. Bails out if depth exceeds the limit or the same issue appears twice, returning a sentinel error that the caller turns into "fall back to base branch + log warning".

## Layer A: merge-ordering + retarget

`internal/loop/automerge.go`, in `pollAutoMergeOne` between `syncAutoMergeLabel` (line 89) and the merge decision (line 196):

1. **Merge-order gate.** Before the CI/mergeability checks, call `r.dependencyPRs(ctx, issue)`. If any dep has an open, unmerged PR, return nil (no-op, like `CIStatusPending`). Do **not** clear waiting-for-review here — the PR may already be passing review; we are only blocking the auto-merge button. Do not escalate; this is normal waiting.

2. **Retarget on parent merge.** If `detail.Base != p.HeadBranch` (or the configured base — read via `r.Loop.Config.HeadBranch`, same default used at clone time in loop.go:2566) AND we can resolve `detail.Base` to a parent PR via `FindPRByHeadBranch`:
   - If parent PR is `Merged`: call `Tracker.UpdatePRBase(ctx, detail.Number, p.HeadBranch)`. Then `clearWaitingForReview` and **return nil** — the next tick will see UNKNOWN mergeability and route through the existing merge-base-forward path (the conflict-fix lane already pushes a merge from the new base into B). Persist the retarget in meta (`retargetedAt`) so we don't loop if the forge rejects the change.
   - If parent PR is `closed` (not merged): treat the dependency chain as broken. `clearWaitingForReview`, retarget to `p.HeadBranch` exactly as above, and post a one-shot comment ("Parent #A closed without merging — retargeting to base").
   - If parent PR is still open: that's the merge-order gate above; we wouldn't reach this branch.

3. **Compose with merge-fix lane.** A retarget triggers the existing UNKNOWN-mergeability nudge → conflict-fix relaunch on subsequent ticks, which already respects `MergeFixConcurrency`. No new lane needed.

Add a small helper `r.parentForChildPR(ctx, detail) (*tracker.PRDetail, error)` so the gate and retarget paths share a single lookup.

## Layer B: stacked PR creation

`internal/loop/dependencies.go` — split `unmetDependencies` into:
- `dependencyState(ctx, issue)` returning `{Unmet []UnmetDep, StackParent *depPR}`. A dep with an open PR is moved from `Unmet` → `StackParent` (if there is exactly one). Multiple open-PR deps stay as `Unmet` (fall back to the original gate — stacking on two parents is ill-defined).
- `unmetDependencies` keeps its current signature for callers that just want the blocking view; internally it delegates to `dependencyState`.

`internal/loop/loop.go` start path (around line 2382 where the prompt is rendered):

- Resolve `dependencyState` for the issue. If `StackParent != nil`:
  - **Clone base branch:** `r.cloneBaseFor(n)` returns `StackParent.PR.Head` instead of `r.Loop.Config.HeadBranch`. Plumb a new arg through `seedClone` / `clone.SeedFromCache` (currently uses HeadBranch hardcoded at loop.go:2566 and 2577). Cycle-detection + max-depth via `transitiveParentChain` — on cycle, log and fall back to HeadBranch.
  - **Prompt template:** extend `agent.Issue` (or add a sibling render struct) with `BaseBranch string` and `PRTarget string`. Default both to `r.Loop.Config.HeadBranch`; for stacked issues, set both to `StackParent.PR.Head`.
  - **Meta:** persist `stackParent=<issue#>` in `meta.New(r.metaDir(n))` so `pollAutoMergeOne` can fast-path the parent lookup without re-parsing the body.

`example/loop/agentloop/prompts/code.md`:
- Update the "Commit your work on a new branch" section to reference `{{.BaseBranch}}` for the branch-off point and `{{.PRTarget}}` for the `gh pr create --base` / `forge pr create --base` flag, with a note that these default to the configured base when no dependency is open.
- Add a paragraph explaining: "If you were asked to base your work on another PR's branch, do not rebase or force-push if that parent PR updates — agentloop will retarget you when the parent merges."

## Edge cases (call out explicitly in tests)

- **Multiple direct dependencies, multiple open PRs** → fall back to start-gate (B waits). Test: `TestStartGateAppliesWhenMultipleParentsOpen`.
- **Force-pushed parent** → child's clone is now behind; the existing UNKNOWN-mergeability nudge handles this (the agent merges base into the PR branch). No extra logic needed; document in code comment.
- **Cycle (A depends on B, B depends on A)** → `transitiveParentChain` returns sentinel; both issues fall back to HeadBranch. Test: `TestCycleFallsBackToBaseBranch`.
- **Typo'd dependency (`#999999`)** → keep current `depReasonNotFound` blocking behaviour, with one change in Layer B: only block if the typo is the *only* dependency. If there are real, satisfiable deps alongside, still treat the typo as a hard block (it might be a real issue we can't see).
- **Dependency closed without a PR** (manual close) → treated as resolved (no PR to wait for, no parent to stack on).
- **Parent PR's branch was deleted before child retarget** → `UpdatePRBase` may 404; on error, post a `NeedSupervisor`-bound comment rather than thrashing. Bounded by `retargetAttemptsKey` in meta (budget = 3).

## Tests

`internal/loop/dependencies_test.go`:
- `TestDependencyStateSplitsOpenPRFromUnmet`
- `TestStartUsesParentBranchAsCloneBase` (mocks `clone.SeedFromCache` to assert the branch arg)
- `TestStartFallsBackOnMultipleOpenParents`
- `TestStartFallsBackOnCycle`
- `TestCodePromptReceivesBaseBranchAndPRTargetFields`

`internal/loop/automerge_test.go` (extending the existing `seedReadyPR` fixture to set `Base`):
- `TestAutoMergeBlocksWhenDependencyPROpen` — B is otherwise mergeable; assert no `MergePR` call.
- `TestAutoMergeRetargetsAfterParentMerged` — assert `UpdatePRBase(B, "main")` is called and waiting-for-review is cleared.
- `TestRetargetThenConflictFixForwardsChild` — combine with `MergeableUnknown` budget so the relaunch path fires.
- `TestParentClosedWithoutMergeRetargetsAndComments`
- `TestRetargetBudgetExhaustedEscalates` — 3 failed `UpdatePRBase` calls → `NeedSupervisor`.

`internal/tracker/...` — table-driven test for `UpdatePRBase` against the forge fake, mirroring the existing `UpdatePRBody` coverage.

## Docs

- `README.md` — add a "Stacked PRs" section under the auto-merge docs. Include: how `Depends on #N` is now interpreted; that B's PR opens against A's branch when A is open; that merges proceed bottom-up; that re-targeting happens automatically. Cross-reference `MergeFixConcurrency` for the lane that handles the post-retarget forward-merge.
- `example/loop/agentloop/prompts/code.md` — see Layer B above.
- `internal/loop/dependencies.go` — top-of-file comment updated to describe both the start-gate path and the stacked path, including the multi-parent fallback rule.

## Out of scope (per issue)

`syncAutoMergeLabel` is not touched. The merge-order gate sits *before* the merge decision, so the existing label-mirroring composes cleanly: an `automerge`-labelled child still won't be merged until its parents are.
