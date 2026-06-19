## Goal

Replace the plan-PR delivery model with an in-place managed block in the issue description. After this change, a planning agent's output is upserted into the issue body between HTML-comment markers, feedback is collected from issue comments only, and no plan branch or do-not-merge PR is created.

Existing plan PRs and issues are left untouched.

## Behaviour change

- **Output**: the agent's final message lands in the issue body inside `<!-- agentloop:<prompt-name> -->` / `<!-- /agentloop:<prompt-name> -->`. The current "link to plan PR" content of that managed block is replaced with the plan markdown itself, so re-runs overwrite in place via the existing `prependManagedSection` semantics.
- **Re-runs**: triggered by the existing label flip on the issue (no PR involved).
- **Feedback**: only issue comments are polled. Inline diff comments disappear with the PR — call this out in the prompt.
- **No git operations**: no plan branch, no commit, no force-push, no clone needed for the plan path.
- **Legacy plan PRs and issues**: left as-is. No reaper, no migration, no comment, no close. An already-open plan PR keeps its current content until a human closes it; an issue whose body still has the old "[View and comment on the plan]" link gets that link overwritten the next time the planning agent runs (the managed block has the same marker, so `prependManagedSection` replaces it in place).

## Code changes

### `internal/loop/plan.go`

- Replace `publishPlanPR` body (lines 119-155) with:
  1. `fresh, err := r.Tracker.GetIssue(ctx, issue.Number)`
  2. `body := prependManagedSection(fresh.Body, planSectionMarker(p.Name), ensureTrailingNewline(text))`
  3. `return r.Tracker.UpdateIssueBody(ctx, issue.Number, body)`
- Delete `planBranchName`, `planFilePath`, `planPRTitle`, `planPRBody`, `writePlanCommit`, `gitCmd`, `createOrUpdatePlanPR`, `readPlanPR`, `issueFromPlanBranch`, `planStageLabels`, `planPRClosedComment`, `reconcilePlanPRs`, `maybeClosePlanPR`, `closePlanPR`.
- Keep `prependManagedSection`, `appendManagedSection`, `prependBody`, `appendBody`, `stripManagedSection`, `ensureTrailingNewline`, `recordCodePR`, `storeGetter`, `codePRWriter` — still used by other flows.

### `internal/loop/loop.go`

- `postResult` (lines 2495-2504): unchanged — it already branches on `p.UpdateIssueBody` and calls `r.publishPlanPR`. The body of `publishPlanPR` is what changes.
- Update the doc comment on `postResult` (lines 2485-2494) to describe the new managed-block behaviour (no PR, no link).
- `pollPRFeedbackOne` (lines 2185-2218): when `p.UpdateIssueBody` is true, set `pr = nil` and skip the PR-comment list call. Restructure the early-return so we still proceed if there are new issue comments. Concretely:
  - Hoist `issueComments, err := r.Tracker.ListIssueComments(ctx, n)` and the issue-comment filter so they run regardless of PR presence.
  - For `UpdateIssueBody=true`: skip the `readPlanPR` lookup, the `ListPRComments` call, the `prFeedbackLastIDKey` read/write, and pass `nil, nil` for `prComments` / `prNewComments` to `buildPRFeedbackBody`.
  - For other prompts: keep today's branch + PR-comment behaviour.
- `buildPRFeedbackBody` (line 2371-): confirm it tolerates a nil `pr`. If not, accept `pr == nil` and elide the "PR …" header/link section in that case.
- `Run` (lines 320-330): remove the `r.reconcilePlanPRs(ctx)` call entirely. Nothing replaces it — old plan PRs are left alone.
- `ensureLabels` (lines 365-369): drop the `PlanPRLabel` ensure-call now that the loop no longer opens plan PRs. The constant `PlanPRLabel` itself stays (it is also referenced by `mirrors.go` and `codepr.go`), so any pre-existing PR carrying that label is still skipped by the code-PR reaper just like today.
- `hasPlanPrompt` (lines 416-424): becomes unused once the `PlanPRLabel` ensure-call is dropped. Delete it.

### `internal/loop/locks.go`

- Leave `planPRNumberKey` / `planPRURLKey` constants (lines 126-136) and their on-disk values alone. The new code does not read or write them; any value persisted by a previous version is harmless dead data. They can be removed in a much later cleanup PR; not part of this change.

### `internal/config/defaults/plan.md`

Replace lines 8-22 (preserve front-matter) with prompt text describing the new flow:

> You are a planning agent.
>
> Read the issue description and write a concise, concrete implementation plan.
>
> Your final message is published by agentloop into a managed block inside the issue description itself (between `<!-- agentloop:<name> -->` markers). Emit only the plan markdown — no greeting, no preamble, no "here is the plan" framing. Re-triggering the prompt overwrites the block in place.
>
> Users leave feedback as comments on the issue; on the next tick the new comments are forwarded back to you so you can revise the plan. Do not push commits yourself.

### `example/loop/agentloop/prompts/plan.md`

Same edit as `defaults/plan.md`.

## Tests

- `internal/loop/plan_test.go`: delete tests for branch/commit/PR creation, `reconcilePlanPRs`, `maybeClosePlanPR`, `issueFromPlanBranch`, `planStageLabels`. Add:
  - `TestPublishPlanWritesToIssueBody` — verifies a fresh issue gets `<!-- agentloop:plan --> … <!-- /agentloop:plan -->` containing the plan text.
  - `TestPublishPlanReplacesExistingBlock` — verifies a re-run replaces the previous block in place, preserves surrounding body, doesn't touch other managed blocks (e.g. `agentloop:waiting`).
  - `TestPublishPlanReplacesLegacyLinkBlock` — verifies that an issue body still carrying the old "[View and comment on the plan](…)" content inside the same `agentloop:<name>` markers gets that content replaced with the plan markdown on the first new run (no special migration code; just the in-place semantics of `prependManagedSection`).
  - `TestPublishPlanIsIdempotentOnIdenticalText` — same text in, same body out.
- `internal/loop/loop_test.go`:
  - Delete `TestEnsureLabelsCreatesPlanPRLabel` (line 3631) and the negative-case test at line 3656 — the loop no longer ensures `PlanPRLabel`.
  - `buildPRFeedbackBody` tests (lines 3732, 3751, 3771): replace the plan-prompt cases (which today construct a `pr` from `planBranchName`) with cases that pass `pr == nil`, asserting the produced prompt body cleanly describes issue-comment feedback only.
  - `TestPollPRFeedback*` planning cases: no longer pre-populate plan-PR meta; instead post issue comments and assert that the agent resumes via the `UpdateIssueBody=true` path.
- `internal/loop/codepr_test.go`: tests that skip PRs by `PlanPRLabel` (lines 167, 199-207) keep working — `PlanPRLabel` still exists as a constant and the code-PR reaper still honours it, so a stray pre-existing plan PR continues to be left alone by the code-PR sweep.

## Out of scope (deliberate)

- No data migration, no reaper for old plan PRs, no automated comment or close on them. Maintainers can close lingering plan PRs by hand if/when they want.
- The `do-not-merge` (`PlanPRLabel`) constant stays in the codebase — it's still referenced by `mirrors.go` and `codepr.go`'s skip logic, both of which remain correct for any pre-existing PR that still wears it.
- No change to the code-PR flow, the waiting/reverse-dep blocks, or the issue-link block.

## Verification

- `go test ./internal/loop/...` green.
- Manual smoke 1 (fresh issue): label a fresh issue with `loop/plan`; confirm the issue body grows a managed block containing the plan, no PR opens. Add an issue comment; confirm the next tick resumes the agent and rewrites the block.
- Manual smoke 2 (legacy issue body): pre-seed an issue body with the old `<!-- agentloop:plan --> [View and comment on the plan](https://…) <!-- /agentloop:plan -->` content and an existing open `plan-issue-<N>` PR. Run the plan prompt. Expected: the issue's managed block is overwritten with the plan markdown; the old PR is untouched (still open, still carries `do-not-merge`).
