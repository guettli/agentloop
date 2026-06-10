# Root cause

The user posted feedback as a comment **on the issue itself** (`issues/313#issuecomment-4666957462`) at 05:46:48Z, four minutes after issue #313 transitioned to `loop/plan-done` (05:42:01Z).

agentloop's post-OutputLabel feedback path is `pollPRFeedback` in `internal/loop/loop.go:1845`. It iterates issues in the prompt's OutputLabel and, for each, calls `r.Tracker.ListPRComments(ctx, pr.Number)` (line 1896) — i.e. it consults **only the plan PR's comments**, never the issue's. The plan PR body asks reviewers to use the "Files changed" tab, but a comment posted on the issue body is invisible to the system. The 14-minute delay is a red herring: no code path will ever pick up that comment.

(`maybeRedoForUpdate` in `loop.go:1199` does notice issue-body/comment updates, but only between the agent's start and its OutputLabel transition. After OutputLabel, only PR comments are polled.)

# Fix

Treat new allowlisted **issue comments** the same way `pollPRFeedback` already treats new PR comments: forward them as a follow-up prompt, resume the acpx session, push the revised plan via `publishPlanPR`. Reuse the existing `MaxPRFeedback` budget, rate limit and resume machinery — the user's expectation ("planning runs in parallel, my feedback should land") is already satisfied by the existing relaunch flow; the gap is only the input source.

## Changes

**1. `internal/loop/locks.go` — add one meta key**

```go
// issueFeedbackLastIDKey: maximum forges.Comment ID on the issue body
// that was forwarded (or considered "already known") at OutputLabel time.
// Mirrors prFeedbackLastIDKey but for issue comments. Not reset by cleanup.
const issueFeedbackLastIDKey = "issue-feedback-last-id"
```

**2. `internal/loop/loop.go` — initialize the baseline at OutputLabel transition**

In `finishOne`, just before `SetLabels(... target)` (around line 1046, only when `target == p.OutputLabel` and `p.MaxPRFeedback > 0`), fetch `ListIssueComments` and persist the current max ID into `issueFeedbackLastIDKey`. This prevents the very first poll from re-forwarding every pre-existing comment as "new feedback".

Do the same in `holdForCI` (the CI-gate variant of the success path) and in `pollCIGateOne` when it eventually transitions to OutputLabel, so both terminal paths into OutputLabel are baselined.

**3. `internal/loop/loop.go` — extend `pollPRFeedbackOne` to merge two sources**

Rename internal helper to `pollFeedbackOne` (keep `pollPRFeedback` as the per-prompt entry point for back-compat with stats / external naming). Refactor the body so:

- Fetch PR comments (as today) → filter against `prFeedbackLastIDKey`.
- Additionally fetch `r.Tracker.ListIssueComments(ctx, n)` → filter against `issueFeedbackLastIDKey`. Skip the issue comment that the bot itself just wrote via `CreateComment` (already covered by the existing `agentloopCommentPrefix` filter).
- Combine into one chronologically-ordered slice. If empty, return.
- Continue with the existing budget / rate-limit / clone / SetLabels / dispatch path — unchanged.
- After dispatch, persist **both** max IDs (`prFeedbackLastIDKey` and `issueFeedbackLastIDKey`), increment `prFeedbackAttemptsKey` once (the budget covers a feedback round, regardless of source).

**4. `internal/loop/loop.go` — extend `buildPRFeedbackBody` to label sources**

When rendering the resume prompt, prefix each comment with its origin so the agent knows which surface the maintainer used:

```
### Comment 1 by @guettli (on the issue)
…
### Comment 2 by @guettli (on the plan PR)
…
```

Wording stays otherwise the same; the existing plan-vs-code branch (`p.UpdateIssueBody`) still applies.

**5. `internal/config/defaults/plan.md` — adjust the user-facing instruction**

Drop the "Files changed tab only" wording in the embedded plan prompt and in `planPRBody` (`internal/loop/plan.go:43`). Replace with:

> Leave feedback either as a comment on the issue, or as an inline diff comment on the **Files changed** tab. Both are forwarded to the planning agent on the next tick. Do not merge this PR.

This makes the documented behaviour match the new code and removes the trap the user hit.

**6. `internal/loop/notify.go` (or wherever resume comments are formatted) — adjust the resume-note wording**

The comment posted on relaunch currently reads "new PR feedback on #N". Generalize to "new feedback on #N" so the source isn't misrepresented when the trigger was an issue comment.

# Tests

Add to `internal/loop/loop_test.go`:

- **`TestPollFeedbackForwardsIssueComment`** — issue in OutputLabel, plan PR exists, `issueFeedbackLastIDKey` initialised, allowlisted user posts an issue comment → asserts the resume body contains the comment text labelled "(on the issue)" and that `prFeedbackAttemptsKey` increments by 1.
- **`TestPollFeedbackForwardsBothSources`** — one new PR comment AND one new issue comment in the same tick → both are included, budget counter goes up by 1, both `*LastIDKey` are advanced.
- **`TestPollFeedbackIgnoresPreOutputLabelIssueComments`** — issue had user comments BEFORE OutputLabel transition; `issueFeedbackLastIDKey` is baselined; first poll forwards nothing.
- **`TestPollFeedbackIgnoresAgentloopBotIssueComments`** — bot's own `agentloop: …` comments are filtered out via the existing prefix check.
- **`TestFinishOneBaselinesIssueFeedbackLastID`** — after a successful plan run transitions to OutputLabel, `issueFeedbackLastIDKey` equals the max comment ID at transition time.

Re-use existing `fakeTracker` (already has `ListIssueComments` and `ListPRComments`, per the comment at `loop_test.go:80`).

# Out of scope

- Issue **body** edits post-OutputLabel. The body carries bot-managed sections (plan-PR link, runs summary), so a diff would need section stripping; useful but a separate change.
- A dedicated `MaxIssueFeedback` budget. Sharing `MaxPRFeedback` keeps the user model simple; revisit if the combined budget proves too tight.
