# Updating a plan — design plan

When a planning agent has already posted a plan and the maintainer wants the
plan revised, the natural flow today is "re-add `loop/plan` to the issue".
The agent then runs again and posts a **new comment** containing the new
plan. The previous plan stays in place, so the issue body grows with every
revision: the original prompt at the top, the first plan further down, the
second plan further down still, then the third. None of those comments is
marked "stale" and nothing tells a reader (human or coding agent) which one
is the **current** plan. This document explores how to fix that.

## Question (from the maintainer)

> When I want a plan of an agent to be updated, then the agent creates a new
> comment. This is bloat. The issue now contains the old and the new text.
> Create a plan how to improve this.
>
> Idea: when I set label `loop/plan` the agent creates a new issue containing
> the plan. This has the benefit that the issue to implement the plan only
> contains the plan. Not my initial text. But that's just one idea. Several
> solutions are possible. Create at least three solutions how to improve the
> flow of updating a plan.

## Background: what exists today

- The default plan prompt
  ([`internal/config/defaults/plan.md`](internal/config/defaults/plan.md),
  shipped to users as `example/loop/agentloop/prompts/plan.md`) ends with
  *"Your final message is posted back to the issue as a comment."*. The
  loop runner enforces that by calling `r.Tracker.CreateComment(...)` in
  the success path of `finishOne`
  ([`internal/loop/loop.go:611`](internal/loop/loop.go)) — there is no
  alternative output channel.
- The forge wrapper agentloop uses
  ([`internal/tracker/tracker.go`](internal/tracker/tracker.go)) currently
  exposes `CreateComment`, `SetLabels`, `ListIssuesByLabel`, `GetIssue`,
  `EnsureLabel`, `FindPRByBranchPrefix` and `GetCIStatus`. It does **not**
  expose any comment-edit or issue-body-edit operation. The underlying
  `github.com/git-pkgs/forge` SDK *does* support updating an issue's body
  (`IssueService.Update` with `UpdateIssueOpts.Body *string`) and creating
  a new issue (`IssueService.Create`); editing an existing comment is not in
  the SDK at the time of writing.
- A re-trigger happens entirely via labels: a human removes `loop/plan-done`
  and re-adds `loop/plan`. The loop has no concept of "this is the second
  run of plan on the same issue" — every successful run posts a new comment
  and moves to `loop/plan-done` exactly the same way.

So the bloat is structural: the prompt's contract ("post a comment") and the
loop's success path ("`CreateComment` then move label") together mean every
plan revision is *additive*, never replacing.

## The three options

Each option is described as a self-contained change. They are not mutually
exclusive — a hybrid is possible (for example, option B's body marker plus
option C's pinned comment) — but each one on its own already solves the
"old and new plan coexist forever" problem stated in the issue.

### Option A — `loop/plan` spawns a sibling "plan" issue

This is the maintainer's own idea. When the planning agent finishes, instead
of commenting on the request issue, it **creates a new issue** whose body
*is* the plan. The original "request" issue keeps the human's prose; the
new "plan" issue is the thing a coding agent (or human) implements.

Concretely:

- The plan prompt's contract becomes: "Open a new issue titled
  `Plan: <original title>` whose body is the plan, and link both ways".
  The plan agent uses `forge issue create --title … --body …` (forge is
  already on PATH per [`pr-plan.md`](pr-plan.md) §1).
- The loop moves the **request** issue to `loop/plan-done` and posts a
  single short comment "Plan: #NNN" linking the new issue.
- Updating a plan = re-adding `loop/plan` to the original request issue.
  The planning agent reads `<!-- agentloop:plan-issue: #NNN -->` from
  the request body (or from a structured field in per-issue meta) and,
  on this second run, **edits the linked plan issue's body** via the
  forge SDK's `IssueService.Update` (Body field) instead of creating a
  new one.
- A coding agent picks up the plan by being pointed at the plan issue
  (`loop/code` label on issue #NNN, not on the original request).

Pros:

- Clean separation: when a coding agent runs against the plan issue it
  sees *only* the plan, not the maintainer's initial brainstorm. This is
  exactly the benefit the maintainer named.
- Each plan revision is one *edit* of one body, not a new comment.
  GitHub/GitLab show "edited" indicators and full edit history per the
  forge UI, so reviewers can still see what changed.
- The original conversation thread stays focused on the request — clarifying
  questions and acceptance criteria live there.

Cons / costs:

- The loop now has to model a relation between two issues. Per-issue meta
  already supports arbitrary key/value pairs
  ([`internal/meta/meta.go`](internal/meta/meta.go)), so storing
  `plan-issue-number` is easy, but the request-issue ↔ plan-issue link is
  a new concept that has to be surfaced in the README and in the
  state-machine docs.
- Doubles the number of issues. A repo with many planning runs accumulates
  paired issues that need closing/archiving. We would want a "close the
  plan issue when the request issue closes" hook, or accept the drift.
- Cross-issue navigation cost: every reader has to click through "see plan
  in #NNN" to get the plan. For tiny one-line plans this is heavier than a
  comment.
- The plan agent needs a new tool surface: today it only emits text; here
  it has to call `forge issue create` / `forge issue edit` and store the
  resulting issue number somewhere the next run can find it. This is the
  largest behavioural change of the three options.

### Option B — Maintain a single "current plan" section in the issue body

Keep everything on one issue. The plan agent writes the plan into a
**delimited section of the issue body** instead of into a comment. On
re-trigger it *replaces* the content between the delimiters, so the issue
body always shows the most recent plan immediately under the maintainer's
original prose.

Concretely:

- The plan prompt's contract becomes: "Edit the issue body — keep
  everything outside the markers untouched, replace everything inside the
  markers with your plan. If the markers are absent, append them at the
  end of the body."
- The markers are HTML comments so they are invisible in the rendered
  issue but stable to parse:

  ```text
  <maintainer's original text — never touched>

  <!-- agentloop:plan -->
  ## Current plan

  <plan body, rewritten on every run>

  <!-- /agentloop:plan -->
  ```

- Implementation uses the forge SDK's `IssueService.Update` (with
  `UpdateIssueOpts{Body: &newBody}`) wired through a new
  `Tracker.UpdateIssueBody(ctx, number, body) error` method.
- The loop runner, on a successful plan run, parses the agent's final
  message for the plan section, splices it into the current issue body
  between the markers, and POSTs the updated body. **No comment is
  created.**

Pros:

- The issue body becomes the single source of truth: anyone (human, coding
  agent, dashboard) who reads the issue sees the maintainer's request
  *and* the latest plan, in that order, without scrolling past stale
  comments.
- No new issues, no cross-issue navigation. Old plans are still
  discoverable via the issue body's edit history on the forge.
- The change to the coding prompt is small: the existing trailer
  ([`internal/agent/agent.go`](internal/agent/agent.go) — see also
  [`pr-plan.md`](pr-plan.md) §2 for the templating direction) already
  appends the issue body to every agent run, so the plan is automatically
  in the coding agent's context with no further changes.

Cons / costs:

- agentloop is now *editing* the user's content. We need to be defensive:
  if the maintainer accidentally deletes the markers (or rewrites the
  body manually between runs) the next run must not lose their text. The
  rule "absent markers ⇒ append" handles the first case; we still need to
  decide whether a maintainer-edited plan section is preserved (probably
  yes: only replace the section if the run was triggered by `loop/plan`).
- Forge body edits show up in the issue's "edited" indicator, which can
  surprise watchers. Some users may dislike a bot editing "their" issue.
- Edit history exists but is forge-specific (GitHub shows it, Forgejo
  shows it; the UX varies) and is not as discoverable as a comment thread.
- The maintainer cannot easily compare "plan v1" vs "plan v2" without
  using the forge's edit-history UI. (A workaround: the loop can keep a
  copy of each plan revision in `loops-data/.../NNNN.meta/run-XXXX/` —
  it already writes the agent's final message there.)

### Option C — A single pinned "current plan" comment, rewritten in place

Hybrid of the two above: keep the plan as a **comment** (so the maintainer's
issue body stays read-only and uncontested), but make it *the same* comment
across runs.

Concretely:

- On the first successful plan run, agentloop posts the plan as a comment,
  exactly as today, and remembers the comment's ID in per-issue meta
  (`loops-data/.../NNNN.meta/plan-comment-id`).
- On subsequent runs, agentloop replaces that comment's body with the new
  plan instead of creating a new one.
- If the stored ID is missing (first run, manual cleanup) the loop falls
  back to creating a new comment and recording the new ID.
- The plan comment is prefixed with a tiny header line — e.g.
  `<!-- agentloop:plan -->` plus a visible `> _Current plan (revised
  YYYY-MM-DD HH:MM UTC)_` — so a reader can tell at a glance that this
  is the latest plan and not one of the maintainer's own comments.

Pros:

- Closest to today's UX: a comment thread, no body edits, no extra issues.
- Each revision is a clear, single artefact: there is one comment titled
  "Current plan" that always reflects the latest run.
- Per-issue meta already persists across cron ticks
  ([`internal/meta`](internal/meta/meta.go)), so the storage cost is
  trivial.

Cons / costs:

- **Requires forge SDK support for editing comments**, which the bundled
  `github.com/git-pkgs/forge` does **not** currently expose (it has
  `CreateComment` and `ListComments`, but no `UpdateComment` /
  `EditComment`). This option therefore has an upstream dependency: either
  a PR to `git-pkgs/forge` adding `IssueService.UpdateComment` (the
  underlying APIs exist on GitHub/GitLab/Gitea/Forgejo) or a temporary
  agentloop-side shim that calls the GitHub REST API directly — at the
  cost of breaking the forge-agnostic guarantee.
- Forge UIs typically *do not* notify subscribers on a comment edit, only
  on a new comment. Maintainers used to email/Slack notifications when a
  new plan lands will have to actively re-check the issue. A workaround
  is to post a tiny "plan updated, see <comment-link>" *additional*
  comment on each rewrite — but that re-introduces (smaller) bloat.
- Coding agents that consume "all comments on the issue" still see only
  one plan, which is correct; but the original brainstorm of the
  maintainer is still inline above, mixed with the plan. (Compare with
  option A, which fully separates the two.)

## Comparison at a glance

| Concern                                              | A. Sibling issue          | B. Body marker            | C. Pinned comment            |
|------------------------------------------------------|---------------------------|---------------------------|------------------------------|
| Does the request issue stay free of plan bloat?      | Yes (plan elsewhere)      | Yes (one section)         | Yes (one comment)            |
| Does the coding agent see only the plan?             | **Yes** (sole content)    | No (request + plan)       | No (request + plan)          |
| Forge SDK changes required?                          | None                      | Add `UpdateIssueBody`     | **Add `UpdateComment` upstream** |
| Loop/state-machine changes required?                 | New cross-issue link      | New body-edit step        | New per-issue meta key       |
| Does agentloop edit user content?                    | No (creates new issue)    | **Yes** (issue body)      | No (its own comment)         |
| Revision history visibility                          | Issue edit history        | Issue body edit history   | Comment edit history         |
| Cost to a casual reader scanning the issue           | Has to follow a link      | Reads issue body          | Reads issue body + 1 comment |
| Notifications fire on update?                        | Yes (new issue events)    | Edit notification (weak)  | **No** (edit is silent)      |
| Number of new artefacts per repo over time           | High (paired issues)      | Low                       | Low                          |

## Recommendation

If the goal is *purely* to stop the bloat with the least new machinery,
**option B (body marker)** is the smallest change: one new tracker method,
one prompt rewrite, no new issues, no upstream SDK dependency, and the
coding agent automatically picks up the plan via the existing body-trailer
path.

If the goal stated in the issue's "benefit" framing dominates — *"the
issue to implement the plan only contains the plan"* — then **option A
(sibling issue)** is the right answer: it is the only option that gives a
coding agent a body containing only the plan, with no surrounding human
brainstorming. The price is more issues to track and a real cross-issue
link to model in the loop.

**Option C (pinned comment)** is attractive in isolation but blocks on an
upstream forge change; if that change is done anyway for other reasons
(comment-edit is genuinely useful for the failure-comment and CI-fix paths
too), C becomes the cheapest of the three because it leaves the
state-machine and the prompt contract almost untouched.

The maintainer can pick — or stage them: B is a useful intermediate step
that does not preclude A later (a request issue with a body-marker plan
can be split into a sibling plan issue any time), and C can be retrofitted
on top of either once the SDK supports it.

## Out of scope (explicitly not now)

- Programmatically diffing plan revisions in the UI — every option above
  preserves history through some forge mechanism; building a custom
  "plan history" view is a separate feature.
- Automatic detection of "the maintainer rewrote the plan section by
  hand" in option B — covered briefly in the cons but a full conflict
  policy can wait until the basic flow is in.
- Changing the re-trigger UX itself (today: remove `loop/plan-done`, add
  `loop/plan`). Issue #71 already streamlined the merge re-trigger via
  `loop/merge` re-add; the same shape works here unchanged.

## Implementation steps (when one option is picked)

For **A**:

1. Teach the plan prompt to call `forge issue create` (and on re-trigger
   `forge issue edit --body …`) and to print the resulting issue number
   so the loop can extract it.
2. Persist `plan-issue-number` in per-issue meta and read it on the next
   run via the prompt template (extend `agent.Issue` with a
   `PlanIssueNumber` field, surfaced as `{{.PlanIssueNumber}}`).
3. Replace the trailing "post comment on this issue" step in
   `finishOne` with "post a one-line link comment pointing at the plan
   issue".
4. Document the two-issue model in the README and ship an updated
   `example/loop/agentloop/prompts/plan.md`.

For **B**:

1. Add `Tracker.UpdateIssueBody(ctx, number, body) error` wired to
   `forges.IssueService.Update` with `UpdateIssueOpts{Body: &body}`.
2. In `finishOne`, when the finishing prompt is the plan prompt, splice
   the agent text between `<!-- agentloop:plan -->` markers in the
   current issue body and call `UpdateIssueBody` instead of
   `CreateComment`. If markers are missing, append them.
3. Update `example/loop/agentloop/prompts/plan.md` to instruct the agent
   to emit only the plan (no preamble), since the loop wraps it in
   markers.
4. Add tests: marker absent ⇒ appended; marker present ⇒ section
   replaced; maintainer text outside markers preserved.

For **C**:

1. Upstream: add `IssueService.UpdateComment(ctx, owner, repo, number,
   commentID int64, body string) error` to `git-pkgs/forge`, with
   GitHub/GitLab/Gitea/Forgejo backends. (Or, as a stop-gap, an
   agentloop-internal GitHub-only call, clearly documented as a
   temporary deviation from forge-agnosticism.)
2. Add `Tracker.UpdateComment` plumbing through to that SDK call.
3. In `finishOne`, when the prompt is `loop/plan`, look up
   `plan-comment-id` in per-issue meta. Present ⇒ update; absent ⇒
   create and record the new ID.
4. Ship the small visible header (`> _Current plan (revised …)_`) as part
   of the comment body so a reader can tell the comment is
   agentloop-maintained.
