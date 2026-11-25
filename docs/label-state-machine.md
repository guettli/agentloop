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

Because an escalated issue is skipped by every prompt lane (and by the
`@`-mention answer lane), a plain comment left on it would otherwise go
unacknowledged. To close that gap, agentloop watches `NeedSupervisor`
issues and, on the first new comment from an allowlisted author after an
escalation, posts a single explanatory reply — the issue is paused, and
removing the label resumes it. The reply is once per escalation (a
supervisor and reporter can keep discussing without agentloop chiming
in), and it re-arms when the label is cleared and later re-applied.

AgentLoop enforces `loop/*` uniqueness itself (most forges have no
mutually-exclusive label groups). Missing labels are created on first
run.

## Built-in `plan` and `code` prompts

The default workflow is embedded in the binary:

| Prompt | InputLabel  | OutputLabel      | QuestionsLabel        | CI gate                | Concurrency |
|--------|-------------|------------------|-----------------------|------------------------|-------------|
| plan   | `loop/plan` | `loop/plan-done` | `loop/plan-questions` | —                      | >1          |
| code   | `loop/code` | `loop/code-done` | —                     | `loop/code-ci-pending` | 1           |
| review | `loop/review` | `loop/review-done` | —                 | —                      | 1           |
| monitoring-report | `loop/monitoring-report` | `loop/monitoring-report-reviewed` | — | — | 1 |
| alert-report | `loop/alert-report` | `loop/alert-report-reviewed` | — | — | 1 |
| sre | `loop/sre` | `loop/sre-reviewed` | — | `loop/sre-ci-pending` | 1 |
| triage | `loop/triage` | `loop/triage-done` | — | — | 3 |
| repo-check | `loop/repo-check` | `loop/repo-check-done` | — | — | 1 |
| retro | `loop/retro` | `loop/retro-done` | — | — | 1 |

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
agent to fix failures along the way. See [Answer &
advance](#answer--advance) for the shortcut that lets you post your
answers **and** add `loop/code` in one go without tripping the
multi-label guard.

### A plan run must produce a plan

A plan run whose final message is empty, or which leaks raw tool-call
markup (`</tool_call>`, `</function>`, `<parameter=` and similar control
tokens the model was supposed to wrap a tool call in), does **not** reach
`loop/plan-done`. Nothing is published, the previously stored plan block
is left untouched, and the issue escalates to `NeedSupervisor` with a
comment naming the defect and quoting the rejected text.

Recovery is the normal escalation recovery: remove `NeedSupervisor` and
agentloop re-runs the plan prompt against a fresh session. There is no
automatic retry on purpose — the model just emitted something that was
not a plan, and a human should see that it happened.

Markup inside backticks or a fenced code block does not count, so a plan
that *discusses* tool-call syntax publishes normally.

The same leak check applies to every other stored agent artifact: a
review verdict, a comment-style result, a `@`-mention reply, a repo-chat
reply and a repo-move justification are all rejected rather than stored,
each surfacing the rejection where the person waiting for it will look.

Plan blocks stored broken *before* this check existed keep their labels —
no retroactive escalation sweep runs over them. The AgentLoop Web UI
shows a **Plan malformed** chip on such an issue instead, with the
detector's reason in the tooltip.

### Answer & advance

You often want to do two things at once on a `loop/plan-done` or
`loop/plan-questions` issue: **answer** the plan's open questions and
**advance** to coding. The natural GitHub UX is to post your answers as a
comment and then add `loop/code`.

The catch is timing. A comment on a plan issue re-triggers the plan
agent — the issue flips to `loop/plan-in-process` while the agent folds
your answers into the plan. If you then add `loop/code`, the issue
briefly carries **two** `loop/*` labels (`loop/plan-in-process` +
`loop/code`), which normally means "ambiguous state → escalate to
`NeedSupervisor`".

AgentLoop recognises this pair — one prompt's `InProcessLabel` **or**
`QuestionsLabel` plus a **different** prompt's `InputLabel` — as a
*queued transition* rather than a conflict. It drops the queued label,
records the intent, posts a note, and lets the answers lane run. Once
there is no plan work left, the issue moves **straight to your queued
label** (`loop/code`) instead of `loop/plan-done` — no need to remove the
plan's label by hand.

The `QuestionsLabel` half matters because the label usually arrives
*before* your comment has flipped the issue to `loop/plan-in-process`:
for that second the pair is `loop/plan-questions` + `loop/code`. That
shape used to read as "stale terminal marker + live input label", which
discarded the answers lane (#1492).

So the recommended flow is simply:

1. Post your answers as a comment.
2. Add the next-step `InputLabel` (`loop/code`).

You can add the label before, after, or while the answer-triggered
re-plan is running — agentloop queues the handoff either way. Your
answers are folded into the plan by a re-plan first. If nothing picks the
issue up — no pending comment, or the feedback budget / cost cap is spent
— the queued handoff is applied on the **next** tick, not the one that
parked it, so a comment that has not reached agentloop's comment mirror
yet still gets its re-plan. (Two `InputLabel`s with no run in progress,
or an in-process label paired with its **own** `InputLabel`, are still
treated as genuine conflicts and escalated.)

From `loop/plan-done` the pair needs no queue: the terminal marker is
simply dropped and `loop/code` is kept, so coding starts on the next tick.

Three guarantees hold for every `loop/*` transition, not just this one
(#1492):

- **The move is computed from a fresh read of the issue's labels.** A
  transition rewrites the issue's *whole* label set, so a label added
  while the tick was in flight used to be erased by a write computed from
  a minutes-old snapshot. Such a label is now queued (or honoured
  directly, when the run it would wait for has already finished) instead.
- **A label agentloop does drop is named in a comment.** A silent drop
  leaves an issue looking finished when it is not — that is how #1490 sat
  on `loop/plan-done` for three hours.
- **Non-`loop/*` labels survive.** An `automerge` (or `Urgent`) added in
  the same window is preserved, because the write is computed from the
  fresh label set.
- **A move never falls back to the stale snapshot.** If the fresh read
  fails, the move fails and is retried on the next tick.

A parked handoff survives a retry of the same stage (rate limit, auth
hold, infrastructure / OOM / capacity backoff): the retried run still
hands off when it finishes. An escalation to `NeedSupervisor` clears it,
and the escalation comment names the label to re-add.

Only one handoff can be parked per issue: first wins. A second,
competing `InputLabel` is reported as ignored in a comment rather than
replacing the parked one, so you can see which label is actually queued
and re-add the other afterwards.

`ciPendingTimeout` (default 30m) bounds two waits inside the CI gate:
the ordinary "CI has been reporting pending on the PR for too long" case
and — since #923 — the "the code agent finished but no PR was ever
opened for this issue" case (typically a run that committed locally but
failed to push the branch). Both are disabled by setting
`ciPendingTimeout: 0` (preserving the pre-watchdog "wait forever"
behaviour).

The short deadline only applies to CI that has not got going (no check
queued, runner stuck, workflow misconfigured). Since #1574, if a workflow
run for the PR's head commit is actively executing (`in_progress` on
GitHub and Gitea, `running` on GitLab) when the deadline passes, the
gate keeps waiting, because a slow but healthy CI (for example on a
loaded runner) is not stuck. Running CI escalates only after 6h, which is
GitHub Actions' maximum job runtime, so a hung workflow still reaches
`NeedSupervisor` eventually. Both limits are measured from when CI first
reported pending, so time spent queued counts too. If `ciPendingTimeout` is
set above 6h, that longer value also applies to running CI.

`pendingInfraTimeout` (default 3m) bounds how long the watchdog waits
before failing a worker Pod that is wedged **before the agent ever
started** — a missing image-pull secret (`CreateContainerConfigError`), a
bad image (`ImagePullBackOff` / `InvalidImageName`), a failed init
container. Such a Pod never trips Kubernetes' `DeadlineExceeded` on its
own, so without this it sits in `Init`/`Pending` until the Job's
`activeDeadlineSeconds` (≈ the full runtime budget) elapses while the
issue shows "agent running". Once the grace passes, a confirmed infra
start-failure is routed through the normal infra-retry budget
(`maxInfraRetries`) with the real reason surfaced, exactly as if the Job
had already failed. The grace exists so a slow-but-legitimate image pull
or devcontainer build is not mistaken for a stuck Pod. Set
`pendingInfraTimeout: 0` to disable the fast path and wait for the
runtime budget as before.

A run that fails **before the agent is prompted at all** rides the same
`maxInfraRetries` budget, in every lane — not just when the Pod failed to
start. That covers acpx's `sessions ensure` (which is where the model binds,
so a cold container or a provider retry loop happens inside its own 5-minute
bound), the repo's workspace-setup script, and acpx's queue-directory
preflight. The agent-restart budget is deliberately not used for these: a
restart *resumes a persisted acpx session*, and after one of these failures no
session exists, so the restart path's "crashed twice the same way" branch
escalated to `NeedSupervisor` on the second occurrence — turning a `sessions
ensure` that was merely slow into an issue a human had to clear by hand. The
retry note names the step that failed (`session-setup`, `workspace-setup`,
`queue-dir-preflight`) rather than claiming the worker Pod never started, and
the issue still escalates once the budget is spent.

The two watchdogs resolve their timeout differently. The CI-pending
watchdog escalates to `NeedSupervisor` straight away (a PR exists, so a
human needs to look). The no-PR watchdog instead **re-queues the code
phase** — it moves the issue from `loop/code-ci-pending` back to
`loop/code` for a fresh code run (fresh acpx session), bounded by
`maxCIFixes` re-queues, so "the agent forgot to push" self-heals. Only
once that budget is exhausted does it escalate to `NeedSupervisor`, and
that escalation reverts the gate label back to `loop/code` — so removing
`NeedSupervisor` re-runs the code phase instead of dropping the issue
back into the gate to re-arm the watchdog and re-escalate forever (#1231).

If a no-PR gate issue is escalated with the gate label preserved — a
pre-#1231 escalation, or a human who set `NeedSupervisor` manually — then
clearing `NeedSupervisor` re-queues the code phase **immediately** rather
than waiting out a fresh `ciPendingTimeout`: while the issue is parked
under `NeedSupervisor` the gate poll records a marker, and the next tick
after the label is cleared treats it as an explicit "retry now" (still
bounded by `maxCIFixes`). So the documented "remove `NeedSupervisor` to
retry" action takes effect at once (#1233).

The built-in `code` prompt declares a `no-change` route
(`loop/code → loop/code-done`) for the case where the requested change is
already present — for example a `ci-failure` tracker whose workflow has
gone green again. The agent emits `<!-- loop-route: no-change -->` in its
final message; because an explicit route bypasses the CI gate, the issue
advances straight to `loop/code-done` with the agent's explanation instead
of parking in `loop/code-ci-pending` with no PR, where the no-PR watchdog
would otherwise escalate it to `NeedSupervisor` for no real reason (#995).
This stays the path for a genuinely self-healed failure: the daemon's own
"green again" auto-close only fires on a default-branch run and never while
a loop-opened fix PR for the issue is still open (#1490).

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

## Built-in `review` prompt

The `review` prompt is the optional **agent review step** between "CI is
green" and "ready to merge" (issue #1373): a second agent reads the diff the
coding agent produced and decides whether it should land.

It is **inert until a repo opts in**. Point the `code` prompt's
`ciPassLabel` at `loop/review` and the CI-pass transition hands the issue to
the reviewer instead of straight to `loop/code-done`:

```
loop/code → loop/code-ci-pending → (CI green) → loop/review → verdict
```

The reviewer emits one of three routes:

| Route token | Target | Effect |
|-------------|--------|--------|
| `approve` | `loop/code-done` | the change is good — the issue lands in the coding prompt's terminal state, where auto-merge (or the human's merge) takes over |
| `changes-requested` | `loop/code` | concrete defects — the findings are stashed and folded into the coding agent's next run, which re-opens the CI gate and is reviewed again |
| `blocked` | `NeedSupervisor` | the change cannot be judged, or is wrong in a way notes cannot fix |

A run that emits **no** route has not decided anything, so it escalates to
`NeedSupervisor` rather than parking on `loop/review-done` — a state no poll
acts on and no UI offers an action for. (`loop/review-done` remains the
prompt's declared terminus; nothing routes there today.)

**Auto-merge checks the approval, it does not infer it.** `pollAutoMerge` only
scans the coding prompt's `outputLabel`, and with the gate wired that label is
reachable only through the reviewer's `approve` route — but positional is not
enough once "unreviewed" is an ordinary state (a parked review lane, a label
moved by hand). An approving review therefore records the approval against the
issue, and auto-merge declines an open PR that has none, or one marked
`review-blocked`: it logs, says so in the issue's summary, and leaves the PR for
a human. Two paths deliberately bypass the review: the `code` prompt's
`no-change` route (there is no PR to review) and a PR that merged while the CI
gate was still waiting (there is nothing left to block). Repos with no review
step are unaffected — the gate is wired only when the review prompt's
`approve` route targets that label **and** some other prompt feeds the review
(its `ciPassLabel` or a route points at `loop/review`). The built-in `review`
prompt is loaded into every repo, so its route alone does not count.

One migration note: an issue already sitting at the coding prompt's
`outputLabel` when this ships carries no recorded approval, so auto-merge
declines it once and a human merges it or sends it back through review.

`changes-requested` is bounded by the review prompt's `maxReviewCycles`
(default **2**): after that many rounds the issue goes to a human instead of
starting another code + CI + review lap. The counter resets when a review
approves and at escalation, so clearing `NeedSupervisor` starts a fresh round.
`maxReviewCycles: 0` escalates on the first hand-back — useful for an
annotate-only review that should never re-queue the coder. A reviewer and a
coder that are not converging need a person.

### Reviewing with a different agent

The point of the step is **model diversity** — one agent writes, a different
one reviews. A prompt's `tool:` names an entry in the repo's acpx-config
`tools:` list and applies to every run of that prompt:

```yaml
# acpx-config
agent: claude
globalArgs: [--approve-all, --model, "opus[1m]"]
tools:
  - name: gemini
    label: ai/gemini
    agent: gemini
    globalArgs: [--approve-all]
    model: gemini-3.1-pro-preview-customtools
```

The tool names **its own** `model:`. Anthropic ids are not portable, so the
base's `opus[1m]` must not reach a gemini run; agentloop drops an inherited
model for a tool that switches `agent:` (and logs that it did), but the id the
reviewer should actually run on is a decision worth writing down.

```yaml
# the review prompt's front-matter
tool: gemini
```

`tool:` is the per-phase counterpart of the per-issue tool **label**. A label
routes a whole issue to one agent, which cannot express "code on Claude,
review on Gemini" — one issue carries the same labels through plan, code and
review. When both apply, the prompt's `tool:` wins for that prompt's runs.
Naming a tool the acpx-config does not declare is a config-load error, never a
silent fallback to the base agent: a review that quietly ran on the model that
wrote the code is worth less than no review. If the acpx-config changes under a
running loop and the name stops resolving, the review lane parks rather than
falling back — see below.

A review prompt with **no** `tool:` runs the base config, i.e. the agent that
wrote the code. That cannot be a config-load error (the built-in prompt ships
without a `tool:`, because tool names are yours), so config load logs a warning
instead, naming the review prompt, the prompt feeding it and the agent they
share. If you adopt the built-in review prompt, add a `tool:`.

Note that a tool override replaces `globalArgs` wholesale, which is usually
what you want — a base config that pins an Anthropic model must not leak that
flag into a Gemini run.

### When the reviewer cannot start

A reviewing agent that cannot start **at all** — acpx's `sessions ensure` fails,
the workspace-setup script fails, or a non-claude reviewer reports an auth
failure — is a fleet-level fault, not this issue's failure: every other issue
reaching review will fail the same way. Before issue #1411 each of them burned
its own `NeedSupervisor` escalation, which was also indistinguishable from a
genuinely bad PR.

What happens now:

1. The failing run is retried on the prompt's `maxInfraRetries` budget with the
   usual infra backoff, so a flake still gets its review.
2. When that budget is spent the **review lane parks**: one loud log line, one
   notification, and one comment on the issue that hit it — all keyed on the
   failure's cause, so a fault that keeps failing does not keep alerting. The
   issue waits at the review `inputLabel` carrying `review-blocked`, with its
   review-cycle count untouched (no review happened, so none was spent).
3. Further issues reaching review are **not dispatched**. They get the
   `review-blocked` marker and nothing else — visibly queued behind one named
   fault. Coding continues; only the review lane stops.
4. Nothing escalates. `review-blocked` is a marker, not a state: the first
   review run that reaches its agent again clears the park and strips the label
   from every issue carrying it. A 30-minute backstop re-probes so a transient
   fault recovers on its own.

The park is per-loop (like the auth hold), so a fleet where two repos share a
broken reviewer raises two notifications rather than one per issue. The
`reviewer_hold_active` gauge is what to alert on — see
[docs/alerting](alerting/README.md).

A mid-review failure is deliberately *not* in this class: a run that produced
output and then died, timed out, OOMed or finished with no verdict is about
that review, and keeps its per-issue handling.

The `tools:` list lives in the repo's acpx-config, edited in the **acpx-config**
card on the repo's detail page (`GET`/`PATCH /api/v1/repos/{name}/acpx-config`,
both gated on the write scope because the config can carry an `env:` map); the
per-prompt `tool:` is a field on the prompt editor.

### What the reviewer sees

The per-issue clone is reset to the base branch at the start of every run, so
a `reviewsPR` prompt gets an `## agentloop: pull request under review` section
naming the PR, its head branch (already fetched) and its base — without it the
agent would review the base tree and report that it found nothing wrong. An
issue with no code PR escalates instead of dispatching.

The verdict is posted as a comment **on the pull request**, through the tracker
(so the redaction boundary still applies) and prefixed with the `agentloop:`
marker every comment the loop writes carries. That prefix is what stops the
review coming back on the next tick as "new maintainer feedback" and
relaunching the coding agent: the comment is posted by the loop's own
allowlisted account, and the feedback filter skips exactly those comments.

## Built-in `alert-report` prompt

The `alert-report` prompt root-causes a single firing alert. An external
adapter opens one issue per Alertmanager alert (labelled `loop/alert-report`
plus a non-`loop/` `alert` marker), a non-AI generator writes a factual
report into the body, and then the agent reviews that report — running live
follow-up queries against Parca / ClickHouse / VictoriaMetrics — and posts a
**conclusion** comment before agentloop moves the issue to
`loop/alert-report-reviewed`. It never opens a PR; when a concrete fix is
warranted it files a follow-up `loop/code` issue. The end-to-end pattern and
the parts that live outside agentloop core are documented in
[Alert → report → AI conclusion](alert-to-conclusion.md).

## Built-in `sre` prompt

The `sre` prompt is agentloop's OpenSRE-style loop (issue #1166): a firing
Prometheus alert becomes a pull request or an evidence-linked conclusion,
without a human paging through dashboards first.

The in-tree receiver `POST /alerts/{loop}` accepts an Alertmanager webhook
delivery, the **traditional (non-AI) summarizer** in `internal/alert` turns the
firing group into a factual issue body, and agentloop opens one issue per
alertname+severity labelled `loop/sre` plus a non-`loop/` `sre-alert` marker
(the dedup key, so a flapping alert updates one ticket rather than spamming new
ones — the same shape as the `ci-failure` marker). The `sre` agent then
root-causes the alert — using whatever live query tools are wired at the agent
layer — and drives it to one of two outcomes:

- **a pull request** with a concrete fix (a GitOps manifest change, a tuned
  alerting rule, or — after cloning the referenced application repo — an
  application fix). The loop gates on CI in `loop/sre-ci-pending` exactly like
  the `code` prompt before advancing to `loop/sre-reviewed`; or
- **a conclusion comment** when no code change is warranted, ending with the
  `<!-- loop-route: no-fix -->` marker so the issue advances straight to
  `loop/sre-reviewed` (the same shortcut the `code` prompt's `no-change` route
  gives, so an analysis-only outcome is not held in the CI gate waiting for a PR
  that never arrives).

The loop runs on the **GitOps repo** (its own `RepoURL`); when a fix belongs in
the application code the agent clones that repo itself. The receiver is
per-repo opt-in (`sreAlertsEnabled`) and authenticated with the loop's
`webhookSecret`. The end-to-end setup — Alertmanager webhook config, the
summarizer, and the outcomes — is documented in [OpenSRE in agentloop](sre.md).

## Built-in `retro` prompt

The `retro` prompt is a retrospective on agentloop's *own* runs: it mines
recent acpx run history for **harness gaps** — the times the worker
environment, not the agent, was at fault (a missing binary, a permission
denial, a timeout, a repeatedly-retried tool, an unreachable resource) — so
they can be fixed before they cost another run. Add `loop/retro` to any issue
and, like `repo-check`, the run's deliverable is not a comment on the trigger
but a **fresh issue** filed via `reportIssue`: labelled `retro-report` (a plain,
non-`loop/` marker so it survives the plan workflow) plus `loop/plan`, so the
planner turns each gap into work. Successive retros chain to one another, and
the trigger moves to `loop/retro-done` and can be re-armed. The retro agent
reads the run history through the same read-only observability stacks the
[weekly monitoring report](../AGENTS.md) uses (otelhouse logs/traces, where the
acpx transcript lands; VictoriaMetrics; Parca), so a loop without those
credentials provisioned reports that it cannot run and stops.

(Not to be confused with the `agentloop retro` CLI command, which prints a
read-only run-cost summary across loops; the retro *prompt* is the LLM-driven
harness-gap analysis described here.)

## Built-in `triage` prompt

The `triage` prompt walks the issue backlog one issue at a time and drives
each open issue to a terminal decision. A human (or `agentloop triage seed`,
below) adds `loop/triage`; the agent reads the issue **and the repository
code**, then routes the issue to exactly one outcome:

| Route token | Target | Effect |
|-------------|--------|--------|
| `close-done` | `close` | already implemented / obsolete — issue is closed |
| `close-duplicate` | `close` | duplicate of another issue — issue is closed |
| `queue` | `loop/plan` | actionable — handed to the planner |
| `backlog` | `later` | valid but not now — parked under the `later` label |
| *(no route)* | `loop/triage-done` | needs a human decision the code can't settle |

Two things make triage different from the other built-ins:

- **The `close` route target.** `close` is a reserved route target (not a
  label), like `NeedSupervisor`. When a route resolves to `close`, agentloop
  posts the agent's final message as a comment **and then closes the issue** —
  so a closed issue always records why. The prompt forbids a `close-*` route
  without concrete evidence (a `path:line`, commit SHA, merged PR, or the
  canonical duplicate issue number); with no evidence the agent must route
  `backlog` instead.

- **Triage always comments.** The agent's final message is posted on every
  route before the transition. A triage run that finishes with an *empty*
  final message is rejected and escalated to `NeedSupervisor`: an unexplained
  decision — least of all a silent close — is never applied.

`backlog` routes to `later`, a plain (non-`loop/`) label: it takes the issue
out of the state machine entirely (no `loop/*` label remains) and is created on
first run like any other label. Route targets may now be any of: a `loop/*`
label owned by some prompt, `NeedSupervisor`, `close`, or a plain parking label
such as `later`.

### Seeding the backlog

A prompt does nothing until an issue carries its input label. To feed the
triage loop an existing backlog, run:

```
agentloop triage seed --repo guettli/otelhouse [--limit N] [--dry-run]
```

It adds `loop/triage` to every **open** issue that carries **no** `loop/*`
label (issues the state machine has never touched), skipping anything already
mid-flight or already decided. `--dry-run` previews the issues it would seed
without writing anything; `--limit` caps how many are seeded in one run. The
forge token is read from the environment (`GITHUB_TOKEN` / `GH_TOKEN` /
`FORGE_TOKEN`) exactly like the other commands.

The triage prompt reaches existing repos automatically: on daemon start,
`ReseedBuiltinPrompts` inserts any built-in default a repo is missing (in
addition to refreshing drifted bodies), so a repo created before triage shipped
picks it up on the next rollout — no manual per-repo config needed. The next
tick's `EnsureLabels` then creates the `loop/triage` labels on the forge.

Drop a file in `prompts/` to override or extend the built-ins; see
[`internal/config/defaults/`](https://github.com/guettli/agentloop/tree/main/internal/config/defaults)
for the built-in sources.
