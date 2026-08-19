# Label state machine

Every issue AgentLoop handles carries at most **one** `loop/*` label at
a time — that label is the issue's state. A transition removes the
current label and adds the next one:

```
loop/plan              (InputLabel — selected, waiting for an agent)
   │  agent starts → move
loop/plan-in-process   (InProcessLabel — an agent is working)
   │  success → move                          │  failure → escalate
   ├─→ loop/plan-done       (OutputLabel)     │  add NeedSupervisor
   │   ready to code                          │  (loop/* preserved as a breadcrumb)
   └─→ loop/plan-questions  (QuestionsLabel)
       agent still has open questions;
       new comments re-trigger the agent
       and it flips to loop/plan-done as
       soon as the ## Questions list is empty
```

`NeedSupervisor` is the escalation label. Any issue carrying it is
globally excluded until a human removes it; agentloop then restores the
issue's `InputLabel` and dispatches a fresh agent.

AgentLoop enforces `loop/*` uniqueness itself (most forges have no
mutually-exclusive label groups). Missing labels are created on first
run.

## Built-in `plan` and `code` prompts

The default workflow is embedded in the binary:

| Prompt | InputLabel  | OutputLabel      | QuestionsLabel        | CI gate                | Concurrency |
|--------|-------------|------------------|-----------------------|------------------------|-------------|
| plan   | `loop/plan` | `loop/plan-done` | `loop/plan-questions` | —                      | >1          |
| code   | `loop/code` | `loop/code-done` | —                     | `loop/code-ci-pending` | 1           |
| monitoring-report | `loop/monitoring-report` | `loop/monitoring-report-reviewed` | — | — | 1 |

A human adds `loop/plan` to an issue. The plan agent writes an
implementation plan into a managed block at the top of the issue body,
then agentloop moves it to `loop/plan-done` (ready to code) or
`loop/plan-questions` (still needs the reviewer to answer a `##
Questions` list at the top of the plan). The reviewer answers by
commenting on the issue — every comment forwards on the next tick, and
the plan agent revises its plan and flips the label back to
`loop/plan-done` as soon as no numbered items remain. The human then
adds `loop/code`; the code agent opens a PR; the CI gate holds the issue
in `loop/code-ci-pending` until CI on that PR is green, resuming the
agent to fix failures along the way.

`ciPendingTimeout` (default 30m) bounds two waits inside the CI gate:
the ordinary "CI has been reporting pending on the PR for too long" case
and — since #923 — the "the code agent finished but no PR was ever
opened for this issue" case (typically a run that committed locally but
failed to push the branch). Both watchdogs escalate to `NeedSupervisor`
once the timer expires, and both are disabled by setting
`ciPendingTimeout: 0` (preserving the pre-watchdog "wait forever"
behaviour).

The built-in `code` prompt declares a `no-change` route
(`loop/code → loop/code-done`) for the case where the requested change is
already present — for example a `ci-failure` tracker whose workflow has
gone green again. The agent emits `<!-- loop-route: no-change -->` in its
final message; because an explicit route bypasses the CI gate, the issue
advances straight to `loop/code-done` with the agent's explanation instead
of parking in `loop/code-ci-pending` with no PR, where the no-PR watchdog
would otherwise escalate it to `NeedSupervisor` for no real reason (#995).

`questionsLabel` is optional on any prompt — leave it empty for prompts
that never expect open questions, and every success transitions to
`outputLabel` as before. Only prompts with `updateIssueBody: true`
(today, just the built-in `plan` prompt) have a managed body block for
agentloop to inspect for open questions.

Once the PR is merged the issue is closed. Agentloop reconciles this on
its own on the next tick even when the forge's `Closes #N` auto-close did
not fire (Forgejo/Gitea, cross-repo linkage, edited PR body,
delete-branch-on-merge): the auto-merge scan looks for a merged PR under
the issue's branch prefix and closes the stranded issue with a
PR-linking comment.

When an issue reaches `loop/code-done` without the `automerge` label, the
Web UI surfaces a guidance card at the top of the issue with three
options: **Enable auto-merge** (adds the label so agentloop merges as
soon as CI is green), **Review PR** (opens the PR in the forge) and
**Request changes** (focuses the comment box; a comment resumes the
coding agent).

Drop a file in `prompts/` to override or extend the built-ins; see
[`internal/config/defaults/`](https://github.com/guettli/agentloop/tree/main/internal/config/defaults)
for the built-in sources.
