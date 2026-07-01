# AgentLoop

You create issues, agents do it.

Uses:

- [forge](https://github.com/git-pkgs/forge) to access issue trackers (Github, Gitlab, Forgejo, ...)
- [ACPX](https://github.com/openclaw/acpx) to access agents (Claude, Codex, Gemini, ...)
- Golang

We recommend to run AgentLoop in a separate user account.

Structure. Configuration and data are kept apart:

- `loop/` — configuration. **Meant to be tracked in git** (commit it in your deployment repo so
  the agents' instructions are versioned and reviewable).
- `<loop-data>/` — runtime state (git clones, per-issue metadata, the global lock). Defaults to
  `$XDG_CACHE_HOME/agentloop/<name>` (see "Running" for how `<name>` is derived); pass
  `--loop-data` to override. Not tracked.

```
loop/                                  # config (git-tracked)
  REPO-NAME/
    config.yaml
    acpx-config                        # selects the agent and its flags
    prompts/
      some-name.md
loop-data/                             # runtime state (not tracked)
  agentloop.lock                       # global lock
  REPO-NAME/
    clone-cache/                       # shared local clone, seed for per-issue clones
    issues/
      NNNN/                            # git clone for solving issue NNNN
      NNNN.meta/                       # per-issue metadata (survives clone cleanup)
        run-XXXX/                      # one dir per agent run
```

loop/REPO-NAME/config.yaml:

- Configures the repo URL (like https://github.com/guettli/agentloop)
- Configures a global issue selector. Required: Usernames, otherwise everybody could give
  instructions to agents by creating issues!
- `botUsernames` (list of strings, optional, default empty). A second allowlist
  for trusted forge CI bots (e.g. `forgejo-actions`, `github-actions[bot]`)
  whose issues/comments agentloop should act on. Kept separate from `usernames`
  so a bot cannot be confused with a human author; the two lists must not
  overlap. See the issue-selector section below.
- `botUsername` (string, optional, default empty). The forge login the loop's
  own PAT authenticates as — the account users address with `@<botUsername>` in
  an issue or PR comment to ask a question. When set, agentloop scans each open
  issue/PR every tick for fresh `@<botUsername>` mentions and either dispatches
  an answer agent (asker on the `usernames`/`botUsernames` allowlist) or posts
  a one-line refusal (any other asker). Leave empty to disable the answer lane.
- Global issue exclusion Labels. For example NeedSupervisor
- Name of head-branch. Defaults to "main".
- Per-issue rate-limit ceiling. `rateLimitWindow` (Go duration, default `1h`) and
  `rateLimitMax` (int >= 1, default `10`). See "Rate-Limit" below.
- `defaultPrompts` (bool, default `true`). When true (the default), the
  built-in `plan` / `code` prompts are merged into the loop for any name not
  already supplied by a user file in `prompts/`. Set to false to require every
  prompt to come from `prompts/` (an empty `prompts/` directory then fails to
  load).
- `supervisorNotifyURLs` (list of strings, optional). Each entry is a
  [shoutrrr](https://containrrr.dev/shoutrrr/) URL. When an issue is observed
  carrying `NeedSupervisor` for the first time (set by agentloop itself OR by a
  human), each URL is delivered a one-line "issue #N needs supervisor"
  notification. See "Supervisor notifications" below.
- `idleAlertWindow` (Go duration, default `6h`). The "pushme" idle warning:
  when no agent has been started across this loop for at least the window, a
  brief notification fans out through `supervisorNotifyURLs`. On by default;
  set to `0` to disable. See "Idle alert (pushme)" below.
- `stuckAlertWindow` (Go duration, default `30m`). The stuck-loop warning:
  when input issues are waiting but no agent has started for at least the
  window (an unexplained zero-starts condition), a notification fans out
  through `supervisorNotifyURLs`. On by default; set to `0` to disable.
- `webhookSecret` / `webhookSecretEnv` (string, optional, mutually exclusive).
  Authenticates `POST /webhooks/<loop>` on the daemon's Web UI. `webhookSecret`
  holds the value inline (≥ 16 chars); `webhookSecretEnv` names an env var to
  resolve it from at load time so the secret stays out of git. See "Webhooks"
  below.
- `workerImage` (string, optional, Kubernetes only). Overrides the per-issue
  worker Pod image for this loop instead of the cluster-wide job-template image.
  See "Per-repo worker environments" in `KUBERNETES.md`.
- `devcontainer` (bool, default `false`, Kubernetes only). Builds the worker Pod
  from the repo's `.devcontainer/devcontainer.json` via `coder/envbuilder`.
  When set, `workerImage` becomes the envbuilder fallback image. See
  "Per-repo worker environments" in `KUBERNETES.md`.

**Editor autocomplete.** A JSON Schema for `config.yaml` is published at
`api/config.schema.json` and generated from the loader struct, so the two
cannot drift (`task generate` regenerates it; `task generate-check` fails CI
on drift). Editors with [yaml-language-server][yls] (VS Code's Red Hat YAML
extension, Neovim, Helix, IntelliJ, Zed) pick the schema up automatically
when the file carries this header on its first line — `agentloop init`
already adds it to scaffolded configs:

```yaml
# yaml-language-server: $schema=https://raw.githubusercontent.com/guettli/agentloop/main/api/config.schema.json
```

You then get inline completion, hover docs, type validation and unknown-key
detection. Operators on private mirrors can vendor a copy of the schema and
point `yaml.schemas` at it instead.

[yls]: https://github.com/redhat-developer/yaml-language-server

loop-data/REPO-NAME/issues:
- Directory, for each issue there is a git clone in sub-directory. Example directory 1234 is the git
  clone for solving issue 1234

loop-data/REPO-NAME/issues/NNNN.meta/:
- Sibling metadata directory for issue NNNN (NOT inside the clone, so it survives clone cleanup).
- One file per key-value pair. Used to persist state across ticks (each per-issue agent run is its
  own short-lived process), for example the rate-limit start timestamps and the per-issue agent lock.

loop-data/REPO-NAME/issues/NNNN.meta/run-XXXX/:
- One sub-directory per agent run. XXXX is a timestamp (the run start time), so runs sort
  chronologically and never collide.
- acpx is invoked with `--format json`; its output is written to run-XXXX/output.json.
- Finish and success/failure are read from that JSON (not from a separate exit-code file).

loop/REPO-NAME/prompts/some-name.md:
- Markdown prompt for agent.
- Each prompt declares three labels explicitly, all in the `loop/` namespace (agentloop never
  derives label names — `agentloop init` generates them for new prompts):
  - InputLabel: selects which issues get this prompt (e.g. `loop/plan`). Must not be empty.
    This is the label a human adds to an issue to request the prompt.
  - InProcessLabel: set while the agent runs (e.g. `loop/plan-in-process`).
  - OutputLabel: set when the agent finished successfully (e.g. `loop/plan-done`).
- An issue carries at most ONE `loop/*` label at a time — that single label is the issue's state.
  Transitions are moves (see "Label state machine" below).
- `openOnly` (front-matter, bool, default `true`) selects only open issues. Set to `false` to
  also include closed issues.
- Concurrency level can be defined. By default 1. This is **per prompt**: the maximum number of
  agents triggered by this prompt that may run at once. It is enforced by counting the issues
  currently in this prompt's InProcessLabel. Example: planning prompts (which create no PRs) can
  run concurrently (>1); coding prompts should stay at 1 so agents do not produce conflicting PRs /
  merge conflicts.
- `timeout` (front-matter, Go duration string like `30m` or `2h`) bounds how long a single agent run
  may stay alive. Defaults to `30m`. An agent older than its `timeout` is killed and the issue
  moved to `NeedSupervisor` (see for-each-0 below), so a hung-but-alive agent cannot wedge the
  per-prompt concurrency slot forever.
- `maxRestarts` (front-matter, integer) caps how many times a crashed acpx process may be
  relaunched against the same acpx session before the issue is escalated to `NeedSupervisor`.
  Defaults to `3`; set to `0` to disable restart entirely (a crash escalates immediately). See
  "Locking and crash recovery" below for what counts as a crash. The crash budget is **reset**
  whenever an allowlisted user comment or issue update causes the loop to resume the agent (issue
  #479) — the previous crashes ran against an obsolete prompt context, so the feedback-informed
  attempt starts with a full budget. The independent `maxIssueUpdates` budget still bounds the
  total number of feedback-driven resumes.
- `maxInfraRetries` (front-matter, integer) caps how many times the worker may be re-dispatched
  after an **infrastructure-side** failure: a Pod that never reached the agent (`ImagePullBackOff`,
  `FailedMount`, Job `DeadlineExceeded` before the container started, `Evicted`, `Unschedulable`).
  Defaults to `5`; set to `0` to escalate to `NeedSupervisor` on the first infra failure. The
  budget is separate from `maxRestarts` so a flapping cluster cannot burn the agent retry budget.
  Each retry is delayed with exponential backoff (30s, 1m, 2m, …, capped at 30m). The diagnostic
  reason (e.g. `ImagePullBackOff: Back-off pulling image …`) is posted on the issue so the operator
  can see why the Pod never started.
- `maxTimeouts` (front-matter, integer) caps how many times the same acpx session may be resumed
  after a **mid-flight Job timeout** (the worker container ran but was killed by
  `activeDeadlineSeconds` — Kubernetes `SIGTERM` after the deadline). Defaults to `3`; set to `0`
  to escalate to `NeedSupervisor` on the first mid-flight timeout. The budget is separate from
  `maxRestarts` so a long-but-finite task does not deplete the agent-crash budget; once exhausted
  the diagnostic comment names "repeatedly timed out" instead of a generic "agent failed". The
  per-prompt `timeout` value also flows into the worker Job's `activeDeadlineSeconds`, so raising
  `timeout` on a heavy prompt actually buys the agent more wall-clock time. See issue #298.
- `maxPRFeedback` (front-matter, integer, default `3`) caps how many times the same acpx session
  may be resumed to forward new PR review comments posted by an allowlisted user while the issue is
  in the `OutputLabel` state. Set to `0` to disable PR-feedback forwarding entirely.
- `ciGateLabel` (front-matter, optional `loop/*` label) holds a successful agent run pending CI on
  the PR it opened instead of advancing it to `OutputLabel`. See "CI gate" below.
- `maxCIFixes` (front-matter, integer) caps how many times the same acpx session may be resumed
  to fix a CI failure on its PR before the issue is escalated to `NeedSupervisor`. Defaults to `3`;
  set to `0` to escalate on the first CI failure. Only consulted when `ciGateLabel` is set.
- `ciPassLabel` (front-matter, optional `loop/*` label) re-triggers the prompt instead of advancing
  to `OutputLabel` when CI passes. The label must be an `InputLabel` of some prompt in the same loop
  (typically this prompt's own `InputLabel`). The per-issue clone and acpx session are preserved so
  the agent resumes with its prior context. Useful for a user-written "do one thing per invocation"
  prompt (e.g. rebase → wait for CI → merge); see "CI gate" below.
- `autoMergeLabel` (front-matter, optional non-namespaced label) turns on the per-PR auto-merge
  + self-healing flow on this prompt's `OutputLabel` issues. Empty (the default) disables the
  feature. See "Auto-merge and `waiting-for-review`" below.
- `waitingForReviewLabel` (front-matter, optional non-namespaced label, default `waiting-for-review`
  when set) is the marker agentloop attaches to a code-flow PR that is CI-green, mergeable and
  current with base but has NOT opted in to auto-merge. Only consulted when `autoMergeLabel` is set.
- `mergeMethod` (front-matter, optional, default `squash`) is the forge merge method used when
  auto-merge fires (`squash`, `merge` or `rebase`).
- `maxConflictFixes` (front-matter, integer, default `3`) caps how many times the same acpx
  session may be resumed to merge the base branch into the PR branch and resolve a conflict
  before the issue is escalated to `NeedSupervisor`. The budget is counted **per conflict
  streak**, not over the lifetime of the PR: as soon as agentloop observes the PR as
  mergeable again (the previous conflict was resolved successfully) the counter resets, so
  a later base-branch advance that creates a fresh conflict gets its own `maxConflictFixes`
  attempts. Only consulted when `autoMergeLabel` is set.
- `mergeFixConcurrency` (front-matter, integer, default `1`) caps how many post-PR healing
  relaunches (conflict-fix and CI-fix resumes that move an `OutputLabel`/`CIGateLabel` issue
  back to `InProcessLabel`) may run concurrently. Counted independently from `concurrency`
  so a single coding slot cannot starve behind-base PRs out of their turn to be healed; at
  the same time the cap prevents a thundering herd of rebase agents all touching the same
  base branch at once.
- `maxUnknownMergeabilityPolls` (front-matter, integer, default `5`) bounds how many
  consecutive `MergeableUnknown` observations `pollAutoMerge` will tolerate before treating
  the PR as if it were in conflict and resuming the agent to merge base into the PR branch.
  The merge-base-in push doubles as the forge-side mergeability recompute that GitHub may
  otherwise never trigger for a fast-moving base. Only consulted when `autoMergeLabel` is set.
  Zero disables the nudge (the legacy "wait forever on UNKNOWN" behaviour).

# Glossary

The rest of the README assumes the vocabulary in this section. Capitalised terms
(InputLabel, NeedSupervisor, …) are defined where they appear in the relevant
deep-dive section and only cross-referenced here.

- **AgentLoop** — this project. A Go binary run as a long-lived Kubernetes
  Deployment (`agentloop daemon` / `agentloop scheduler`) that picks up
  labelled issues from an issue tracker and launches an agent for each one.
- **Tick** — one scheduling round inside the long-running scheduler/daemon.
  Each tick runs every loop's reconcile + for-each pass once and dispatches
  per-issue agents as their own Kubernetes Jobs. State that needs to outlive
  a tick lives in `loop-data/REPO-NAME/issues/NNNN.meta/`. The tick summary
  line (see "Tick summary") is one log line per loop per tick.
- **Loop** — the config + runtime state for one repository. On disk: one
  `loop/REPO-NAME/config.yaml` and the matching `loop-data/REPO-NAME/`. Each
  loop is processed concurrently within a tick.
- **Forge** (general term) — umbrella name for an issue tracker / git host:
  GitHub, GitLab, Gitea, Forgejo, Bitbucket. AgentLoop talks to forges to read
  issues, move labels and post comments.
- **forge (Go package)** — [`github.com/git-pkgs/forge`](https://github.com/git-pkgs/forge),
  the library AgentLoop uses to abstract over forges. A single Go interface
  (`Labels().Create`, `Issues().Update`, `Issues().CreateComment`, …) works
  across all supported hosts, so the loop code does not branch on forge type.
- **acpx** — [`github.com/openclaw/acpx`](https://github.com/openclaw/acpx),
  the CLI AgentLoop launches to talk to an agent. It abstracts over agent
  providers (Claude, Codex, Gemini, …) behind a uniform `acpx <agent> …`
  interface, owns the persistent-session store under `~/.acpx/sessions/`, and
  emits machine-readable JSON-RPC output (`--format json`) that the loop parses
  after the run finishes.
- **Agent** — the AI assistant that does the actual work (writes the plan,
  edits the code, opens the PR). Selected per loop in `acpx-config` and invoked
  via `acpx <Agent> …`. Each agent run reads only the issue title + body — never
  comments — so the trust boundary stays at the issue author.
- **Prompt** — a markdown file under `loop/REPO-NAME/prompts/` (or one of the
  built-ins embedded in the binary). The body is the instruction sent to the
  agent; the YAML front-matter declares the prompt's three labels, concurrency,
  timeout, restart/CI-fix budgets, and routes. The built-in `plan` / `code`
  workflow is shipped in the binary; user files in `prompts/` override or add
  to it.
- **Issue** — a tracker issue carrying one `loop/*` label. The label selects
  which prompt runs; the agent works against the issue's title + body and
  opens a PR back when the prompt is a coding prompt. One issue maps to at
  most one prompt at a time (the loop validates `InputLabel` uniqueness).
- **Session** (acpx session) — a persistent conversation record managed by
  acpx, stored under `~/.acpx/sessions/<name>`. A session survives across
  ticks and across crashes of the acpx process: launching `acpx <agent> -s
  <name>` against an existing session transparently resumes it via
  `session/resume` or `session/load`. This is how a mid-run crash recovers
  without losing context.
- **Issue ↔ session relationship** — one issue has exactly one *active* session
  at a time. The session name is `agentloop-<repo>-issue-<NNNN>` (with a `-gN`
  suffix once the session generation has been bumped, see below), stable per
  issue and unique per (repo, issue). A re-trigger of the same issue, a CI-fix
  relaunch, and a crash-recovery restart all reuse this one session so the
  agent keeps its prior context. Cleanup of the clone directory does not touch
  it.
- **Session generation / fresh restart** — a *manual restart* (a human clears
  the `NeedSupervisor` label) bumps the per-issue session generation, which
  changes the session name and so starts a brand-new acpx session instead of
  resuming the old one. This is the escape hatch for an unrecoverable session:
  an escalation often happens precisely because resuming the existing session
  keeps failing (e.g. acpx reports `agent needs reconnect`, where the persisted
  session's agent process is gone and every resume of the stable name hits the
  same wall). Because the name is otherwise deterministic, a plain re-dispatch
  would resume the same broken session forever — the generation bump is what
  makes a manual restart genuinely fresh. An operator can also reset a session
  by deleting it explicitly.
- **Run** — one launched agent process for one issue. Recorded under
  `NNNN.meta/run-XXXX/` (XXXX is the start time). Each run writes its
  `output.json` (the acpx JSON-RPC stream) and a stderr file; the result is
  parsed when the per-issue lock goes stale. A single session can have many
  runs (initial launch, crash restart, CI-fix relaunch, re-trigger…). Old
  run directories are pruned by the cleanup pass (see "Clone lifecycle").
- **Clone** — the per-issue git working copy at
  `loop-data/REPO-NAME/issues/NNNN/`, where the agent edits code and creates
  its PR branch. Reset to the configured head-branch before each (re)use, and
  removed when the issue reaches a terminal state. Distinct from the meta
  directory `NNNN.meta/`, which holds state that must survive clone cleanup.
- **Meta directory** — `loop-data/REPO-NAME/issues/NNNN.meta/`. Per-issue
  persistent state: the per-issue lock, rate-limit timestamps, restart and
  CI-fix counters, `supervisor-notified` marker, and the `run-XXXX/`
  sub-directories. Survives clone cleanup so re-triggering an issue does not
  lose its history.
- **Lock** — a lockfile storing the owning process's PID plus a match string
  expected on that PID's command line (`/proc/<pid>/cmdline`). Two instances:
  the **global lock** (`loop-data/agentloop.lock`, match = the agentloop
  executable name) keeps ticks serialised; the **per-issue agent lock**
  (`NNNN.meta/…`, match = the run's unique prompt path) is the "an agent is
  active for this issue" signal. A lock is stale (and reclaimable) when the
  PID is gone or its command line no longer matches.
- **Label state machine** — every issue carries at most one `loop/*` label;
  that label is its state. Each prompt declares an `InputLabel` (selected,
  waiting), `InProcessLabel` (an agent is running), and `OutputLabel`
  (finished). A "move" removes the current `loop/*` label and adds the next.
  See "Label state machine" below.
- **Route** — an HTML-comment marker (`<!-- loop-route: <token> -->`) the
  agent emits in its final message to pick the next label itself. The token
  is looked up in the prompt's front-matter `routes:` map. No marker → the
  default `OutputLabel`; unknown token → `NeedSupervisor`.
- **CI gate** — a holding state, configured per prompt via `ciGateLabel`,
  for a successful run whose PR's CI still has to pass. Subsequent ticks poll
  CI on the PR; a pass advances the issue (optionally re-triggering the same
  prompt via `ciPassLabel`), a failure resumes the same session with a
  CI-fix prompt. See "CI gate" below.
- **NeedSupervisor** — the escalation label. Set when AgentLoop gives up on
  an issue (failed run, hung agent, exhausted restart budget, ambiguous
  label state, sync conflict, …). Excluded globally, so no new agent starts
  for the issue until a human moves it back to an `InputLabel`. A
  one-line notification is fanned out per `supervisorNotifyURLs` the first
  time the label is observed (see "Supervisor notifications").

  **Restarting an escalated issue.** Remove the `NeedSupervisor` label and
  agentloop will, on its next tick, drop the issue's `loop/<prompt>-in-process`
  label (which `fail()` preserved as a breadcrumb), restore the matching
  `loop/<prompt>` `InputLabel` and post a short note saying so. `start()`
  then dispatches a fresh agent — new acpx session, new clone, fresh
  per-issue budgets (`maxRestarts`, `maxInfraRetries`, `maxTimeouts`,
  `maxCIFixes`, `maxIssueUpdates`). The `loop/code-feedback`-style budgets
  that intentionally survive across `OutputLabel` re-entries
  (`prFeedbackAttemptsKey`, `conflictFixAttemptsKey`) are NOT reset, since
  they describe iterating on a PR rather than re-running the prompt. No
  other label edit is required; you do not need to also flip the loop label
  back yourself (issue #515).
- **Supervisor** — the human on the receiving end of `NeedSupervisor`. Not a
  role configured in AgentLoop, just the operator notified via
  `supervisorNotifyURLs` when an issue needs attention.
- **Allowlisted user** — a username in the loop's `config.yaml` `usernames:`
  list. Only issues authored by an allowlisted user are eligible for any
  prompt — this is the trust boundary that stops a random tracker user from
  instructing an agent. The allowlist is enforced client-side because most
  forges do not filter by author server-side.
- **Trusted automation account** — an entry in the optional
  `botUsernames:` list, used to allowlist forge CI bots (e.g.
  `forgejo-actions`, `github-actions[bot]`, `gitea-actions`) that file
  actionable issues on their own. Once listed, a bot is treated exactly like
  a human in `usernames:` — its issues are picked up and its PR comments
  retrigger agents the same way. Kept separate from `usernames:` so the
  human trust boundary stays readable. **Security tradeoff:** anyone who
  can push to a workflow that runs as one of these identities can task the
  loop, so restrict who can land workflow changes on the default branch and
  keep input-label sets minimal.

# Loop

agentloop runs as a long-lived Kubernetes Deployment (`agentloop daemon` or
`agentloop scheduler`). The leader Pod ticks on its configured cadence
(`--interval`, default 1h) and on inbound forge webhooks; the Lease-based
leader election makes it safe to run multiple replicas.

For every loop/*/config.yaml file it starts a goroutine.

For each config:

for-each-0 (reconcile): The set of running agents and the set of issues carrying a InProcessLabel
(`loop/<prompt>-in-process`) can drift out of sync (a crashed agent leaves a stale label; a label
removed by hand leaves an orphan agent). agentloop reconciles this on **every** invocation before
doing anything else:
- An issue in InProcessLabel whose per-issue lock is stale (PID gone) is treated by for-each-2
  (finished, or failed → `NeedSupervisor`).
- A running agent whose issue no longer carries the matching InProcessLabel is flagged
  (`NeedSupervisor`) — state was tampered with.
- A running agent whose run started longer than its prompt's `timeout` ago (default 30m) is treated
  as hung: agentloop sends SIGTERM and moves the issue to `NeedSupervisor` with an explanatory
  comment. This bounds how long a single agent may wedge the per-prompt concurrency slot.
This makes the per-prompt concurrency count (number of issues in InProcessLabel) trustworthy.

for-each-1: Check if there are matching (open) issues (carrying the prompt's InputLabel). If yes,
then check that the prompt's concurrency limit is not reached and that no agent is active for that
issue (should not happen in the happy-path). then ensure clone in loop-data/REPO-NAME/issues/NNNN exists
and is on the configured head-branch. The directory might already exist. Move the issue to the
InProcessLabel (remove the InputLabel, add the InProcessLabel). Dispatch a per-issue
worker Pod (Kubernetes `batch/v1.Job`) that runs `acpx` in the foreground —
the Job's status is the lock's liveness signal, so a Pod crash surfaces on
the next tick without any /proc plumbing:

- The agent and its flags come from the per-repo acpx-config file. Because the agent runs
  non-interactively (no TTY), the acpx-config **must** auto-approve tool calls
  (`globalArgs: [--approve-all]`); otherwise permission prompts default to "deny" and the agent can
  do nothing.
- The prompt comes from the prompt file (`--file`); the issue title, body, number and URL are
  passed to the agent in addition to the prompt.
- `--format json` is used; output is written to loop-data/REPO-NAME/issues/NNNN.meta/run-XXXX/output.json.
- acpx is invoked in its persistent-session form (`<agent> -s <session>`), not as
  one-shot `<agent> exec`, so a crashed process can be relaunched against the same session in a
  later tick (acpx transparently reconnects via `session/resume` or `session/load`). agentloop runs
  `<agent> sessions ensure --name <session>` synchronously before each launch so the session record
  exists when the prompt is dispatched; no extra setup is needed (acpx maintains `~/.acpx/sessions/`
  itself). The session name is `agentloop-<repo>-issue-<NNNN>` — stable per issue (so a restart
  resumes the same conversation) and unique per repo+issue.

After starting, watch the subprocess for 5 seconds. If it crashes within that window, remove the
InProcessLabel and set the `NeedSupervisor` label so a human can look at it.

for-each-2: Check if agents are finished. An agent is finished when its per-issue lock is stale
(the acpx PID is gone) — only then is the run-XXXX/output.json complete and safe to parse (reading it
while the agent is still running could yield partial JSON). If finished and successful, add the
agent's final output (markdown) as a comment to the issue and move it to the OutputLabel (remove the
InProcessLabel, add the OutputLabel). If it failed, remove the InProcessLabel and add
`NeedSupervisor` instead.

Prompts that set `updateIssueBody: true` in front-matter (the built-in `plan` prompt does) publish
the agent's final output into a managed block inside the **issue body itself**, wrapped in
`<!-- agentloop:<prompt-name> -->` markers, placed at the top of the body so the plan is the first
thing a reader sees. Re-triggering the prompt overwrites the block in place; text outside the markers
is preserved verbatim. No pull request is opened.

Users leave feedback as comments on the issue; agentloop forwards them to the planning agent on the
next tick via the existing PR-feedback flow, so the agent revises the plan and agentloop rewrites the
managed block.

Every output agentloop writes back to the issue (the comment in the default path and the spliced
section in `updateIssueBody` mode) ends with a one-line footer identifying the acpx agent type and,
when set, the operator-supplied account label: `<sub>agentloop · agent: <agent> · account: <label></sub>`.
Set `account:` in `acpx-config` to a free-text label (e.g. `personal`, `work`) so users running
multiple agent logins can tell at a glance which one produced the output. Agent CLIs do not expose
the signed-in account, so this label is the only reliable signal.

The agent works inside the clone and creates a Pull Request itself (via its own tools) when the
prompt is a coding prompt; the PR references the issue. Planning prompts emit only the plan text —
agentloop is what splices it into the managed block in the issue body.

The agent only ever reads the issue **description** (title + body), never comments. This keeps the
trust boundary at the issue author: a non-allowlisted user cannot inject instructions by commenting.

# Locking and crash recovery

The per-issue agent lock lives at
`loop-data/REPO-NAME/issues/NNNN.meta/agent.lock`. It stores enough
information for the next tick to tell whether a previously dispatched run is
still in flight: under Kubernetes that question is answered by polling the
worker Pod's `batch/v1.Job` status, which is the authoritative liveness
signal — when the Job is gone or terminal, the lock is stale and may be
reclaimed.

The lockfile format also records the owner PID, a match string expected in
that process's command line (`/proc/<pid>/cmdline`), and the owner's process
start time (field 22 of `/proc/<pid>/stat`). Those fields are used by tests
and by tooling such as `agentloop status`; under Kubernetes the
`JobDispatcher` is authoritative and the PID/cmdline fields are advisory.

> Lockfiles written before the start-time field was added (no `start` key) fall back to the
> PID-plus-match check only, so a stale legacy global lock on a persistent volume must be deleted
> once when upgrading; every lock written afterwards self-heals.

## Restart after a mid-run crash

A stale per-issue lock whose `output.json` looks **truncated** — at least one JSON-RPC message was
emitted, but no terminal `session/prompt` result and no error — is the signature of the acpx
process dying mid-run (host reboot, OOM, `kill -9`). Because every run dispatches to a stable
per-issue acpx session, the loop runner relaunches a fresh acpx process against the same session
in the next tick rather than escalating: acpx then respawns the agent and reconnects via
`session/resume` (or `session/load`), and a short comment on the issue names the restart number.
The issue stays in its `InProcessLabel`; the per-issue lock is rewritten with the new PID; a new
`run-XXXX/` directory captures the resumed run's output.

The restart is bounded by:

- `maxRestarts` (per-prompt front-matter, default 3) — once exceeded, the issue is escalated to
  `NeedSupervisor`. The counter (and the same-signature streak tracker below) is **reset** whenever
  an allowlisted user comment or issue update triggers a feedback resume, so prior crashes against
  an obsolete prompt context do not deplete the budget of the fresh attempt (issue #479). The
  independent `maxIssueUpdates` budget still bounds the total number of feedback-driven resumes.
- The per-issue rate-limit (10 starts/hour) — every restart counts as a start, so a flapping agent
  cannot loop forever within an hour.
- The watchdog (`timeout`) — a session that never finishes is still killed and escalated.
- **Same-crash-signature streak** (default 2) — when two consecutive crashes hash to the same
  normalised stderr/error signature, agentloop stops resuming and escalates with a tailored
  "agent crashed N times in a row with the same error" note. This caps how fast `maxRestarts` can be
  burned by a deterministic crash and gives the supervisor the real crash trace instead of just the
  cap-reached message (issue #515).

A clean failure (the agent emitted an error message, or finished with a non-success stopReason) is
**not** a crash: relaunching against the same session would just hit the same error, so those still
escalate immediately. Runs started before this feature have no persisted session and also escalate
on a crash (acpx has no session to resume).

Before every resumed launch agentloop refreshes the local branch with upstream changes (via
[`sync-branch`](https://github.com/guettli/sync-branch)): `git fetch origin` followed by merging
`origin/<branch>` and the repository's base branch (typically `origin/main`) into the working copy.
This way the resumed agent picks up commits that landed while it was paused, instead of fixing code
that has already moved on. A merge conflict needs a human, so a sync failure escalates the issue to
`NeedSupervisor` without burning a restart slot.

## Anthropic quota errors: wait, don't escalate

When the agent returns a quota error of the form *"You've hit your limit · resets 9am (UTC)"* —
either via the JSON-RPC `error.data.errorKind = "rate_limit"` classifier or detected from the
message text alone — agentloop does **not** route the issue to `NeedSupervisor`. Instead the
loop writes a cooldown file (`loop-data/REPO-NAME/cooldown.json`) with the reset time it parsed
out of the message (in UTC; the parser refuses any time that is not explicitly tagged `(UTC)`
because Claude's default rendering is in the caller's local zone and cannot be reinterpreted).
The issue is moved back to its `InputLabel` and the per-issue clone is cleaned up; a short
comment names the wait window. On every tick agentloop's `start`/restart paths check the
cooldown and skip work until the reset time has passed, then resume normally on the next tick.

The `status` command surfaces an active cooldown under the loop's header
(`Cooldown: rate-limited until <RFC3339> (in <duration>)`) so operators can tell why a loop
is quiet without grep'ing logs.

## Pre-OutputLabel diff check: react to user updates mid-run

A user may edit the issue (title, body, or a follow-up comment) while the agent is working — and
without this check the agent's answer would be silently posted against stale input. So before
moving an issue to its `OutputLabel`, agentloop compares the issue's current state against a
snapshot it captured at agent start:

- **At start time**: `startOne` persists a snapshot
  (`loop-data/REPO/issues/NNNN.meta/snapshot.json`) containing the issue's title, body and the
  list of comments authored by allowlisted users. Comments by non-allowlisted users (bots,
  strangers) are filtered out — the trust boundary stays at the issue-author allowlist, same as
  for selecting which issues are processed at all. agentloop's own automated comments (every
  note it posts starts with `agentloop:`) are also dropped, even when the bot account is itself
  on the allowlist; otherwise each "resuming (attempt N/M)" note would read as a fresh update and
  re-trigger the check until the budget is spent (issue #128).
- **At finish time**: `finishOne` re-captures the same snapshot and computes a diff. If the diff
  is empty (the user did not touch the issue), the transition to `OutputLabel` proceeds normally.
  If the diff is non-empty, the same acpx session is resumed with a follow-up prompt that
  includes the diff and asks the agent to either adapt its previous answer or re-emit it as-is.
  The issue stays in `InProcessLabel` until the resumed run finishes — and that finish goes
  through the same check, so multiple updates are caught in turn.

The check is bounded by:

- `maxIssueUpdates` (per-prompt front-matter, default 3). Once exceeded, the issue falls through
  to `OutputLabel` even though a late update was observed — the alternative (escalating to
  `NeedSupervisor`) would let one repeat editor wedge an otherwise-good answer. Set to `0` to
  disable the check entirely.
- The per-issue rate-limit (10 starts/hour) — every resume counts as a start, so a tight
  edit/resume loop is naturally throttled.
- `syncBranch` runs before each resume (same as the crash-restart path), so the resumed agent
  sees commits that landed while it was working. A sync failure escalates to `NeedSupervisor`.

The check applies only to the default `OutputLabel` transition. An agent that emitted a route
marker has explicitly signalled "I'm done, hand off to the next prompt"; the next prompt re-reads
the issue from scratch, so a fresh diff check there would be redundant. Similarly, the CI-gate
path's CI-pass transition runs in `pollCIGateOne` and currently bypasses this check; CI-gated
prompts get the snapshot capture and cleanup but not the diff resume.

The update-attempt counter (`issueUpdateAttemptsKey` in the per-issue meta) is independent of
the process-crash budget (`maxRestarts`), the CI-fix budget (`maxCIFixes`) and the
infrastructure-failure budget (`maxInfraRetries`) — the failure modes count different things and
do not deplete each other.

## Infrastructure failures vs agent failures

When the worker Pod fails *before* the agent process can start — for example `ImagePullBackOff`,
`FailedMount`, Job `DeadlineExceeded` before the container ran, an `Evicted` or `Unschedulable` Pod
— `output.json` is never written. agentloop classifies the failure by reading the Pod and Job
status: a container that ever reached `Running` or `Terminated` is treated as an *agent* failure
(the existing `maxRestarts` retry path); a container stuck in `Waiting` (with a known infra-side
reason) or a Job that hit its deadline with no running Pod is treated as an *infrastructure*
failure.

Infrastructure failures are retried separately, against `maxInfraRetries` (default `5`), with
exponential backoff (30s, 1m, 2m, …, capped at 30m). The issue is moved back to its `InputLabel`,
a diagnostic comment is posted naming the reason, and `eligible()` skips the issue until the
backoff timestamp elapses. Only once the infra budget is exhausted does the issue escalate to
`NeedSupervisor`. The infra-retry counter (`infraRetriesKey`) and the agent restart counter
(`restartsKey`) are independent: a flapping cluster cannot consume the agent's separate retry
budget.

## CI gate: hold a successful run until CI passes

A coding prompt may declare a `ciGateLabel` in its front-matter (e.g. `loop/code-ci-pending`). When
set, a successful agent run that would otherwise transition to `OutputLabel` is instead held in
`ciGateLabel`. agentloop then polls CI on the agent's open PR each tick:

- **CI pass** → the issue advances to `OutputLabel` (or to the prompt's `ciPassLabel`, see below)
  and the run is fully cleaned up.
- **CI pending** → the issue stays in `ciGateLabel`; the next tick re-checks. If CI keeps
  reporting pending for longer than `ciPendingTimeout` (per-prompt front-matter, default `30m`),
  the watchdog escalates the issue to `NeedSupervisor` instead of waiting indefinitely. Set
  `ciPendingTimeout: 0` to disable the watchdog and restore the legacy "wait forever" behaviour.
- **CI failure** → the same acpx session is resumed with a CI-fix prompt and the issue moves back
  to `InProcessLabel` for the normal lifecycle to handle the resumed run. The clone directory and
  session name survive the hold, so the resumed agent has its prior context.

The CI-fix loop is bounded by `maxCIFixes` (per-prompt front-matter, default 3). Once exceeded —
or when CI fails on a legacy held issue with no recorded session — the issue is escalated to
`NeedSupervisor`. The CI-fix counter is independent from `maxRestarts` (process-crash budget); the
two failure modes have their own budgets and do not deplete each other. An explicit route emitted
by the agent (any `<!-- loop-route: <token> -->` marker, e.g. `escalate` or `done`) bypasses the
CI gate, since the agent has deliberately redirected the issue.

PR discovery uses the agent's branch naming convention (`issue-<N>-…`): agentloop looks for the
first open PR whose head branch starts with `issue-<N>-`. If no PR has been opened yet, the gate
keeps waiting. If a code PR was opened earlier but is now **closed without merging**, the gate has
nothing left to wait for — the issue is escalated to `NeedSupervisor` rather than waiting forever
(if it was merged out from under the gate, e.g. a human merged it directly, the issue advances as
a CI pass instead). CI status folds together two sources on the PR's head commit — GitHub Actions (and
equivalent) **workflow runs**, which the legacy commit-status API does *not* include, plus any
legacy **commit statuses** — and reduces them: any failure wins, then any pending, otherwise
success. A head commit with no CI signal at all is treated as pending, so the gate keeps waiting.

### CI-pass re-trigger: `ciPassLabel`

A CI-gated prompt may also declare `ciPassLabel` (per-prompt front-matter, an `InputLabel` of some
prompt in the same loop). When set, a CI pass moves the issue to `ciPassLabel` instead of advancing
to `OutputLabel`, and the per-issue clone + acpx session are kept. The next tick picks the issue up
under that input label and re-runs the agent against the same session. This is the building block
for a user-written "do one thing per invocation" prompt — for example a custom merge prompt whose
first run rebases or fixes CI, the gate waits for CI, and on CI pass the same prompt is
re-triggered to perform the actual PR merge. To exit the loop on the final action, the agent emits
an explicit route marker (e.g. `<!-- loop-route: done -->`) — the route bypasses the gate and the
issue advances to `OutputLabel`. Coding prompts that only need to "wait for CI and then mark done"
leave `ciPassLabel` empty (the default) and keep the straight-to-`OutputLabel` behaviour.

## Auto-merge and `waiting-for-review`

A coding prompt may declare `autoMergeLabel` (default empty) plus optional
`waitingForReviewLabel`, `mergeMethod` and `maxConflictFixes` front-matter.
When `autoMergeLabel` is set, agentloop walks every issue in the prompt's
`OutputLabel` each tick and decides what to do with the open PR:

- **PR already merged** → no-op; the "Closes #N" link in the PR description
  closes the issue itself.
- **CI failing** → the same acpx session is resumed with a CI-fix prompt
  (bounded by `maxCIFixes`), so a `code-done` PR that later regressed is
  healed instead of being left broken for the human.
- **PR no longer mergeable (conflict with base)** → the same session is
  resumed with a "merge base into your branch, resolve, push" instruction
  (bounded by `maxConflictFixes`, default 3). agentloop deliberately does
  NOT rebase — a rebase rewrites the PR's commits and would need a
  force-push that could clobber other work. The default `squash` merge
  method flattens the intermediate "merge base in" commits into one.
- **PR mergeability stuck at UNKNOWN** → GitHub computes mergeability
  asynchronously and reports `null` while the calculation runs, but a PR
  behind a fast-moving base may never get its recompute scheduled. The
  default is to wait and re-poll, but after `maxUnknownMergeabilityPolls`
  consecutive UNKNOWN ticks (default 5) agentloop nudges the PR using the
  same merge-base-in path as a definite conflict — the resulting push
  forces a forge-side recompute, and on a real conflict the agent resolves
  it as it would otherwise.
- **CI green AND mergeable**:
  - If the **`automerge`** marker (the non-namespaced `autoMergeLabel`) is
    on the PR, agentloop merges via the forge API and the issue's terminal
    state is reached.
  - Otherwise — **review mode** — agentloop sets
    `waitingForReviewLabel` (default `waiting-for-review`) on the PR
    (idempotent) so a reviewer sees at a glance that this PR is ready
    right now.

Like `automerge`, the `waiting-for-review` marker lives on the **PR**
(where the human is looking), not on the issue. It is cleared whenever
agentloop re-engages to heal the PR (CI breaks, conflict appears) so the
label always means "actually ready right now."

The `autoMergeLabel` is intentionally **non-namespaced** (it lives outside
`loop/`): a maintainer applies it once and it survives every loop/*
state-machine transition until the PR is merged. The matching budget
counter (`maxConflictFixes`) is tracked alongside `maxCIFixes` and
`maxRestarts` — each failure mode has its own bounded retries and they do
not deplete each other. The conflict-fix counter is also reset every
time the PR is observed as mergeable, so a PR that needs to merge
through several base-branch advances gets a fresh `maxConflictFixes`
budget for each independent conflict instead of exhausting one lifetime
cap and being stranded at `NeedSupervisor`.

Post-PR healing relaunches run on a **dedicated merge-fix lane** capped by
`mergeFixConcurrency` (default 1), counted independently from the coding
`concurrency` budget. Without this split, a single coding slot occupied by
a fresh issue would starve every behind-base PR out of its turn to be
rebased — so a busy loop with many open PRs could never catch up. Capping
the lane at 1 by default also prevents a thundering herd of rebase agents
all touching the same base branch at once.

Tick summary keys: `merged=`, `merge_conflict_fixes=`, `waiting_for_review=`.

## Stacked PRs (`Depends on #N`)

A line of the form `Depends on #N` (case-insensitive) anywhere in an issue's
body declares that the issue depends on issue `#N`. agentloop reads these
declarations and uses them to order the work on a dependency chain:

- **Stacked PR creation.** When the dependent (B) is started and the
  parent (A) is still open AND already has its own open code PR, B's
  agent is instructed (via an `## agentloop: stacked PR` section
  appended to the rendered prompt) to base its branch on A's head
  branch and to open its PR with A's branch as the base — not the
  configured `headBranch`. The dependent therefore builds on the
  parent's not-yet-merged work instead of branching from the same base.
  If A has no open PR (it has already merged, or it is still being
  planned), B is held in the original start-gate: the dependency must
  be closed first, or B must have a single open-PR parent to stack on.
- **Merge ordering.** `pollAutoMerge` will not merge B before A. A
  child PR whose base names another open PR's head branch is observed
  every tick but is skipped at the final merge decision until that
  parent PR is no longer open.
- **Retarget on parent merge.** Once A's PR is no longer open (it
  merged into the base branch, or it was closed without merging),
  agentloop rewrites B's base back to the configured `headBranch` via
  the forge edit-PR API and posts a one-line comment on B's issue. The
  forge's mergeability calculation is invalidated by the edit, so the
  next tick either reports `MergeableYes` (B fast-forwards on top of
  the new base and merges normally) or routes through the existing
  `MergeableNo` / UNKNOWN-nudge path so the agent merges the new base
  in and pushes — the same forward-merge mechanism that handles a
  conflict with any other moving base.

Transitive chains (`A ← B ← C`) compose by repeatedly applying these
rules: C is opened stacked on B, B on A; A merges, B retargets and
merges, then C retargets and merges. A direct cycle (A depends on B
and B depends on A) is detected at start time and falls back to the
configured base branch instead of refusing to start either side. A
dependent with **multiple** direct parents that all have open PRs is
ambiguous (which branch should it be based on?), so the loop falls
back to the original start-gate behaviour and keeps the dependent at
its `InputLabel` until all but one parent has closed.

Retarget attempts are bounded by an internal three-strike budget per
issue. A forge that keeps rejecting the edit (e.g. branch protection
forbids the new base) escalates the issue to `NeedSupervisor`. The
post-retarget forward-merge re-uses the existing merge-fix lane, so
`mergeFixConcurrency` still bounds how many rebase agents can touch
the same base branch at once.

Tick summary key: `stack_retargeted=`.

## CI workflow failure tracking

While `ciGateLabel` reacts to CI on the *agent's own* PR, a separate per-tick check looks at the
repository's own GitHub Actions workflows. Each tick (after the prompt loop) agentloop fetches the
most-recent run of every workflow on the repository and, for any whose conclusion is `failure`,
opens an issue titled `CI workflow failed: <workflow name>` carrying the code prompt's `InputLabel`
(typically `loop/code`) plus a `ci-failure` marker label. The code agent then picks it up on its
next start and can investigate and fix the broken CI.

Deduplication is title-exact-match among the open issues that carry the `ci-failure` marker: if a
tracking issue for the same workflow is already open, no new issue is created. The marker label
deliberately sits outside the `loop/` namespace so the loop/* state transitions performed by the
agent's lifecycle preserve it; the dedup check therefore keeps working all the way through the
agent's investigation. Closing the issue (with or without fixing CI) does end the dedup — the next
failing tick opens a fresh one, which is intentional: a misguided close should not silently mask a
still-broken workflow.

The check is a no-op on non-GitHub forges (it relies on the GitHub Actions API) and on loops with
no code prompt to consume the issues. When active, each tick this opens an issue, the tick summary
line counts it under `ci_workflow_issues_created=`.

# Clone lifecycle

When (re)using a clone directory: remove unknown / untracked files and reset to the configured
head-branch (default "main"), so every agent starts from a clean, known state.

To avoid re-downloading the full repository history from the forge for every issue, agentloop
keeps a shared local clone of the configured head-branch at `loop-data/REPO-NAME/clone-cache/`.
At most once per tick it is refreshed (`git fetch origin` + reset to `origin/<head-branch>`), and
a fresh per-issue clone is seeded from it via `git clone --local` (which hard-links pack files on
the same filesystem). The per-issue clone's `origin` URL is then rewritten back to the forge so
the agent's push and any later `git fetch` go upstream — not to the local cache. An existing
per-issue clone is refreshed in place against the forge as before; the cache is only consulted
when a per-issue clone has to be created from scratch.

After cloning, agentloop installs a per-clone `credential.helper` that calls back into agentloop
(`agentloop git-credential`) to look up the forge token at push time — using the same resolution as
forge (`GITHUB_TOKEN` / `GITLAB_TOKEN` / `GITEA_TOKEN` / `BITBUCKET_TOKEN`, then `FORGE_TOKEN`, then
`~/.config/forge/config`). This makes `git push` work non-interactively so a coding agent can open a
PR. The literal token is never written to disk — only the helper invocation is stored in
`.git/config` — so rotating the token needs no rewrite of any clone. If no token is found the helper
emits nothing and the push fails fast rather than prompting (the worker Pod is non-interactive).

SSH override: operators who prefer SSH can set a global rewrite, e.g.
`git config --global url."git@github.com:".insteadOf https://github.com/`, and provide a key; the
credential helper is then dormant.

If the clone contains a `.pre-commit-config.yaml`, agentloop runs `pre-commit install` in it so the
configured hooks fire on commits the agent makes — the agent runs the same checks a developer would
see locally. The step is skipped when the file is missing; `pre-commit` must be on PATH when it is
present (`pip install pre-commit`, or your distro's package).

Cleanup (to bound disk usage) runs when an issue reaches a terminal state for a tick — a successful
finish (move to the `OutputLabel`) or a failure (move to `NeedSupervisor`):

- The per-issue **clone directory** `loop-data/REPO/issues/NNNN/` is removed. It is *not* removed
  while the agent is still running (per-issue lock live). A re-trigger (moving the issue back to the
  `InputLabel`) recreates the clone on the next tick via `clone.Ensure`.
- The per-issue **meta directory** `NNNN.meta/` is kept (small files: lock, k/v state, run history).
- Old **run directories** `NNNN.meta/run-XXXX/` are pruned: a run is kept iff it started within the
  rate-limit window (plus a margin) *or* it is among the most recent few runs (for post-mortem
  debugging). This bounds disk on a frequently re-triggered issue.

Cleanup failures are logged and never flip a finished run's outcome.

## Mirror-lag check

`repoURL` must point at the live forge that also hosts the issues. agentloop assumes one forge for
both code and issues — mirrors are not supported. Two guardrails enforce this so an operator who
points `repoURL` at a stale mirror (issue #449) does not silently feed the agent an out-of-date
checkout:

- On the first tracker construction, agentloop asks the forge whether it actually hosts the
  configured `owner/repo`. A NotFound response is escalated to a `repo-host mismatch` error: the
  daemon logs a one-line diagnostic and skips the loop's tick (it does not crash) so the operator
  can fix the configuration and the next tick recovers.
- On every tick, after fetching `repoURL`, agentloop asks the tracker for the head-branch tip SHA
  and checks that the just-fetched clone contains it. A missing commit is reported as `mirror lag`,
  the tick logs it once, no labels move and no agent is dispatched — a later tick (or webhook
  redelivery) retries once the mirror catches up. PR-feedback and auto-merge relaunches additionally
  verify that the PR's resolved head SHA is reachable in the clone before dispatching.

# Concurrency and merge conflicts

agentloop does not try to prevent merge conflicts for you — it gives you the knobs and you decide.

Per-prompt concurrency only serializes agents *within one prompt*. Two different coding prompts (or
the same prompt across repos) can still run agents at the same time and open PRs against the same
head-branch, which can conflict. Also, while a coding agent works in its clone the head-branch may
move (another PR merges), so the clone can be behind by the time the PR is opened.

It is up to the user to configure this sensibly, for example:
- Keep coding prompts at concurrency 1, and avoid having several coding prompts active at once if
  they touch overlapping code.
- Accept that the agent's PR may need a rebase, and let normal PR review / CI catch conflicts.

# Label state machine

Every issue handled by agentloop carries at most ONE `loop/*` label at a time. That single label is
the issue's state. agentloop moves it through the states:

```
loop/plan              (InputLabel — issue is selected, waiting for an agent)
   │  agent starts → move
loop/plan-in-process  (InProcessLabel — an agent is working)
   │  success → move                     │  failure → escalate
loop/plan-done         (OutputLabel)     │  (add NeedSupervisor; loop/* label is preserved)
```

A move = remove the current `loop/*` label, then add the next one. An escalation to
`NeedSupervisor` is an exception: the current `loop/*` label stays on the issue so the
supervisor sees which step failed. The next tick skips any issue carrying `NeedSupervisor`,
so the preserved `loop/*` label cannot cause a re-trigger.

When an issue reaches the OutputLabel it no longer carries the InputLabel, so it stops matching and
is not picked up again. This is the terminal state.

Re-run: to run an issue again, an allowlisted user moves it back to the InputLabel (`loop/plan`).
That is the only intended re-trigger.

**Expect a few minutes of lag before the agent starts.** agentloop discovers labelled issues
through the forge's labelled-issue search (on GitHub, the Search API), whose index updates with a
delay — a fresh `loop/*` label has been observed to take ~10–12 minutes to become visible. This is
normal; watch for the InProcessLabel (e.g. `loop/<prompt>-in-process`) to appear on the issue once
the agent starts. Wiring up webhooks (see "Webhooks: skip the wait between ticks") avoids the lag,
because the `labeled` event wakes the tick directly instead of waiting for the search index.

These label names are the recommended default; they are configurable per prompt.

## Example: `plan` and `code` prompts

Two prompts in one repo, each with its own label triple:

| Prompt | InputLabel    | InProcessLabel           | OutputLabel       | CI gate                  | Concurrency |
|--------|---------------|---------------------------|-------------------|--------------------------|-------------|
| plan   | `loop/plan`   | `loop/plan-in-process`   | `loop/plan-done`  | —                        | >1 (no PRs) |
| code   | `loop/code`   | `loop/code-in-process`   | `loop/code-done`  | `loop/code-ci-pending`   | 1 (one PR at a time) |

A human adds `loop/plan` to an issue. agentloop runs the plan agent → upserts the plan markdown into
a managed block (`<!-- agentloop:plan --> … <!-- /agentloop:plan -->`) at the top of the issue body,
overwriting the previous block on every re-trigger → moves the issue to `loop/plan-done`. When the
issue is ambiguous the plan opens with a numbered `## Questions` section so the human can clear
those up before any code is written. A human reviews the plan in the issue description and leaves
comments on the issue (answering any questions by number); agentloop forwards them to the planning
agent on the next tick so it can revise the plan and drop the resolved questions. When the plan is
right, the human adds `loop/code` to the same issue (moving it out of `loop/plan-done`). agentloop runs the code
agent, which opens its own PR and exits. Because the `code` prompt declares a `ciGateLabel`, the
issue is then held in `loop/code-ci-pending` until CI on that PR passes: a failure resumes the agent
to fix it (up to `maxCIFixes` times, then `NeedSupervisor`); CI that stays pending past
`ciPendingTimeout` (default `30m`) also escalates to `NeedSupervisor` so a misconfigured workflow
does not silently stall the loop; and only a green CI advances the issue to `loop/code-done`. A
human reviews the code PR and merges it.
Because each prompt's InputLabel is distinct, the issue maps to exactly one prompt at each step.
(See "CI gate" above.)

### Auto-merge: hand off to the forge

agentloop ships no built-in "merge the PR" prompt. The two real workflows are:

- **Auto-merge** — the code agent enables the forge's own auto-merge feature
  (e.g. `gh pr merge --auto` on GitHub, `glab mr merge --auto-merge` on GitLab)
  right before exiting. The forge merges the PR itself once CI is green and any
  required reviews are in. The default `code` prompt body suggests this as an
  opt-in step.
- **Review then merge** — the code agent just opens the PR and exits. A human
  reviews, updates the branch if main has moved (the forge's "Update branch"
  button works), and merges manually. This is the default behaviour with the
  built-in `code` prompt.

In both cases the built-in `code` prompt's `ciGateLabel` keeps the issue in
`loop/code-ci-pending` until CI on the PR passes (resuming the agent to fix CI
failures along the way), so the issue only reaches `loop/code-done` once CI is
actually green — it does not advance the moment the agent exits.

If you want agentloop to actively rebase / fix CI / merge from inside the loop
(the old built-in `merge` prompt's job), drop your own `prompts/merge.md` with
the labels and `ciGateLabel` / `ciPassLabel` / `routes:` plumbing wired
up — the loop machinery for that workflow is still in place; only the embedded
default has been removed.

## Routing: let a prompt pick the next label itself

A prompt can declare a `routes:` map in its front-matter to skip the default
`OutputLabel` and send the issue to a different label based on a token the
agent emits. The token is parsed from a **trailing HTML-comment marker** in the
agent's final message:

```text
<the agent's normal markdown reply>

<!-- loop-route: code-ready -->
```

The marker is invisible when the comment is rendered on the issue. The
`<token>` (letters, digits, `-`, `_`) is looked up in the prompt's `routes:`:

```yaml
---
inputLabel: loop/plan
inProcessLabel: loop/plan-in-process
outputLabel: loop/plan-done          # default when no marker is emitted
routes:
  code-ready: loop/code              # small/scoped → hand off to the code prompt
  needs-design: loop/plan            # ambiguous → run plan again
  escalate: NeedSupervisor           # send to a human
---
```

Semantics:

- No marker (or empty token) → the issue moves to `OutputLabel` (today's
  behaviour, unchanged).
- Marker token matches a key in `routes:` → the issue moves to that target.
- Marker token does **not** match any key → treated as a failure
  (`NeedSupervisor`), because the agent emitted intent the prompt does not
  declare. agentloop never silently demotes an unknown route to the default.

Validation at loop load:

- Each `routes:` value must be either `NeedSupervisor` or a label in the
  `loop/` namespace.
- Each `routes:` value must be a label managed by **some** prompt in the same
  loop (i.e. an `inputLabel` or `outputLabel`) — agentloop only creates labels
  it knows; an unknown label would not exist on the tracker.
- A `routes:` value must **not** be another prompt's `inProcessLabel`:
  routing into a "processing" state with no live agent would jam the issue.

A routed handoff is just a label move — the next tick picks the issue up
under its new label like any other transition. (Within one tick, if the target
prompt is iterated after the source prompt in `prompts/` order, the handoff
may also fire immediately.) The per-issue rate-limit (10 starts/hour by
default) still throttles tight A→B→A loops.

## Uniqueness is enforced by agentloop, not the tracker

`loop/FOO` must be unique per issue: an issue must not carry `loop/a` and `loop/b` at once. Issue
trackers do not reliably enforce this — GitHub has no mutually-exclusive label groups at all, and
GitLab only enforces it for scoped labels (`loop::a`), with differing behaviour across
Gitea/Forgejo. Therefore agentloop enforces it itself: every transition removes any other `loop/*`
label before adding the target one.

If an issue is found carrying more than one `loop/*` label (e.g. set by hand), agentloop tries to
resolve the conflict before falling back to `NeedSupervisor`:

- An `OutputLabel` (e.g. `loop/plan-done`) is a terminal marker for a past prompt run, not a state
  intent. When the only ambiguity is leftover `OutputLabel`(s), agentloop drops them and keeps the
  live label (the `InputLabel` or `InProcessLabel` that names the issue's actual state). This handles
  the common case of a human adding the next prompt's `InputLabel` (e.g. `loop/code`) without first
  removing the previous prompt's `OutputLabel` (e.g. `loop/plan-done`). agentloop posts a short
  comment naming the labels it removed.
- Anything else (two `InputLabels`, `InputLabel` + `InProcessLabel`, etc.) is genuinely ambiguous and
  the issue is moved to `NeedSupervisor`.

# Validation

For one loop/REPO-NAME directory, all InputLabels must be unique across prompts (so one issue maps
to exactly one prompt). InputLabel, InProcessLabel and OutputLabel are three distinct labels per
prompt, so a processing issue can never match its own (or another prompt's) InputLabel.

Because the default names are derived (`loop/<prompt>` plus reserved suffixes `-in-process` and
`-done`), agentloop validates at startup that no prompt's InputLabel collides with another prompt's
InProcessLabel or OutputLabel (e.g. a prompt named `plan-done` would collide with `plan`'s
OutputLabel). agentloop knows the configured label names, so it matches issue labels against those
exactly rather than parsing the suffix blindly.

# Rate-Limit

Avoid continuous starting of agents. For one issue, do not start an agent more often than 10 times
per hour by default.

The limit is configurable per loop in `config.yaml`:

- `rateLimitWindow` (Go duration string, e.g. `1h`, `30m`, `2h`) — defaults to `1h`.
- `rateLimitMax` (integer >= 1) — defaults to `10`.

Both keys are optional; omitting them keeps the historical 10 starts/hour ceiling. Run-directory
cleanup (see "Clone lifecycle") prunes with a margin larger than the configured window, so
rate-limit accounting stays exact after a prune.

The start timestamps are persisted in loop-data/REPO-NAME/issues/NNNN.meta/ (one file per key-value
pair), so the limit is enforced across leader restarts and across worker Pods.

# Dependencies between issues

Sometimes issue B should not be picked up until issue A is finished — for example, planning
"virtual folders" only makes sense after the PR for "refactor the search view" has been merged.
Declare the dependency directly in issue B's body:

```
Depends on #123
```

Variations all work:

- Explicit colon: `Depends on: #123`
- Multiple refs on one line: `Depends on #123, #456`
- Multiple declarations on separate lines.
- Case-insensitive (`depends on`, `DEPENDS ON`).
- Only lines that *start* with the keyword count, so casual prose like
  "this depends on what we discussed in #123" is ignored.

When agentloop considers issue B for an `InputLabel`, it parses these
declarations and fetches each referenced issue:

- Any referenced issue that is still **open** → issue B keeps its `InputLabel`
  and is re-checked on the next tick.
- A referenced issue that is **closed** → that dependency is met. Most forges
  auto-close the issue when its linked PR is merged (via "Closes #N" in the PR
  body), which matches the user's "after PR was merged" intent.
- A referenced issue that cannot be found (typo, deleted) → issue B keeps
  waiting. Silently proceeding on a bad ref would defeat the safety the user
  asked for.

A self-reference (`Depends on #B` in issue B) is ignored so a typo cannot wedge
the issue forever. The tick summary gains a `waiting=<n>` counter for issues
skipped this tick because of an unmet dependency.

## Reverse dependencies

Every tick agentloop also inverts these declarations and writes a managed
`<!-- agentloop:reverse-deps -->` block into the body of issue A listing every
open issue B that declares `Depends on #A`. So opening A shows at a glance
which other issues are blocked on it, without anyone having to maintain the
back-link by hand. The block is reconciled in place: when B drops its
`Depends on #A` line or closes, A's entry for B disappears on the next tick.

# Failure handling

If an agent fails (crashes early, errors, or produces unusable output), remove its `loop/*` label
and set the `NeedSupervisor` label. Issues with `NeedSupervisor` are excluded globally (see
config.yaml exclusion labels), so no new agent is started for them until a human intervenes. A human
re-triggers by moving the issue back to the InputLabel.

# Supervisor notifications

A `NeedSupervisor` label means agentloop has given up on the issue (failed run,
hung agent, ambiguous label state, …) and a human needs to look at it. Quiet
escalations are easy to miss, so each loop can fan a one-line message out to
any number of channels whenever it sees an issue carrying the label that it has
not announced yet.

Configure under `supervisorNotifyURLs` in `loop/REPO-NAME/config.yaml`:

```yaml
supervisorNotifyURLs:
  - smtp://user:pass@smtp.example.com:587/?from=alerts@example.com&to=foo@example.com
  - telegram://<bot-token>@telegram?chats=@fooUser
```

Each entry is a [shoutrrr](https://containrrr.dev/shoutrrr/) URL — the URL
syntax encodes both the channel (mail, Telegram, Slack, Discord, Pushover,
Gotify, generic webhook, …) and the credentials, so adding a channel needs no
code change. URLs are parsed on config load; an unparseable URL fails the
loop at startup.

Behaviour, per tick (after every prompt has been processed):

- agentloop lists every issue currently carrying `NeedSupervisor` — both ones
  it just escalated itself and ones labelled by a human.
- For each new one (no `supervisor-notified` meta key set yet), one Notify call
  is sent that fans out to every configured URL. The key is written **only on
  successful send**, so a transient mail outage is retried automatically next
  tick.
- When a human removes the label (typically by moving the issue back to an
  `InputLabel`), the meta key is cleared on the next tick so a future
  escalation triggers a fresh notification.

The notification body names the issue number, title and URL. The tick summary
gains a `supervisor_notified=<n>` counter for greppability.

# Idle alert ("pushme")

A paid Claude/Anthropic subscription is a sunk cost: if the loop sits idle for
hours nobody is using the tokens that were already paid for. The "pushme" idle
alert warns the operator when no agent has been launched across the loop for a
configurable window — so a labelled-but-stuck issue, an empty input queue, or a
broken token gets surfaced instead of going quiet.

Configure with `idleAlertWindow` in `loop/REPO-NAME/config.yaml` (Go duration,
default `6h`, set to `0` to disable). The feature is on by default. Delivery
reuses `supervisorNotifyURLs`, so no second channel needs to be configured;
when that list is empty the idle alert is a no-op.

Per tick:

- The runner records the most recent agent start in
  `loop-data/REPO-NAME/idle.json` (a sibling of `issues/`, untouched by clone
  cleanup). The first tick after install seeds the timestamp instead of
  alerting immediately.
- If at least one agent was started this tick the timestamp is bumped and any
  previous "alerted" marker is cleared.
- Otherwise, if the silence is `>= idleAlertWindow`, one brief notification is
  fanned out through `supervisorNotifyURLs`. The notification body names the
  loop, how long it has been idle, and what carried each input label this tick
  so the operator can tell "no work labelled" from "agent is blocked".
- The same window doubles as the re-alert dedup interval: once an alert goes
  out, a continued silence only re-notifies after another full window. A
  transient notification failure is not deduped — the next tick retries.

The tick summary line gains `idle_alerted=<0|1>` so a hung loop is also
greppable in the leader Pod's logs.

# How to create the labels in the forge?

agentloop creates the required issue labels in the forge if they are missing: each prompt's
InputLabel, InProcessLabel and OutputLabel (all `loop/*`), plus `NeedSupervisor`. This happens per
repo (e.g. on first run / startup for that config), so the operator does not have to create them by
hand. Every label is created (or updated) with a short description so a reader in the forge UI
knows what triggers each label and where to find the prompt body — built-in prompts say "override
at prompts/<name>.md" and user prompts say "edit prompts/<name>.md". Descriptions are capped at
100 characters (GitHub's per-label limit) and truncated with an ellipsis when they overflow.

This relies on forge being able to create labels, set labels on an issue, and post comments.
Confirmed: forge supports all of these via its Go interface (`Labels().Create`,
`Issues().Update{Labels}`, `Issues().CreateComment`) across GitHub/GitLab/Gitea/Bitbucket — no fork
or CLI fallback needed.

The `loop/*` label "move" uses `Issues().Update` with the full label slice (forge replaces the whole
set in one call). To avoid clobbering other labels, agentloop reads the issue's current labels first
and changes only the `loop/*` one.

Note: the Usernames allowlist must be filtered client-side (on the issue author) — only GitLab
filters by author server-side; GitHub and Gitea ignore it.

# Running

Development uses [Task](https://taskfile.dev). Install the tools the loop needs directly:

- Go — from the version pinned in `go.mod` (https://go.dev/dl/).
- `golangci-lint` — matching the version in `.github/workflows/ci.yml`
  (https://golangci-lint.run/usage/install/).
- Node + `pnpm` — for the pinned `acpx` (`pnpm` via https://pnpm.io/installation).
- `task` — https://taskfile.dev/installation/ (or `go install github.com/go-task/task/v3/cmd/task@latest`).

```
task check          # gofmt + go vet + golangci-lint + go test
task build          # build ./...
task install-acpx   # pnpm install --frozen-lockfile (materializes node_modules/.bin/acpx)
```

`./run task ...` is the same thing wrapped in `direnv exec`, which loads `.env`
and prepends `node_modules/.bin` to PATH. Inside a direnv-loaded shell you can
call `task` directly.

acpx is pinned in `package.json` and `pnpm-lock.yaml`. `task install-acpx` (or
`pnpm install --frozen-lockfile`) materializes it at `node_modules/.bin/acpx`,
which is what agentloop launches — no global `npm install -g acpx` needed. To
bump acpx, edit `package.json` and run `./run pnpm install` to refresh the
lockfile, then commit both files.

Run `agentloop init <repo-url>` to scaffold a new loop. It creates the git-tracked `loop/` config
(with `plan` and `code` prompts) and the `loop-data/` runtime directory. A complete example is in
[example/loop/](example/loop/):

```
loop/                        # commit this in your deployment repo
  agentloop/
    config.yaml              # repoURL, usernames, botUsernames, exclusionLabels, headBranch, defaultPrompts
    acpx-config              # agent + globalArgs: [--approve-all] (required)
    prompts/                 # empty by default; drop *.md here to override built-ins
loop-data/                   # runtime: per-issue clones + NNNN.meta/, global lock
```

`agentloop init` does not write any prompt files: the default `plan` / `code`
workflow is embedded in the binary, so a freshly-scaffolded loop runs the full
plan → code pipeline with no further configuration. Drop a file into `prompts/`
to override one of the built-ins:

- **Replace the body and metadata wholesale.** A file named `prompts/plan.md`
  fully replaces the built-in `plan` (the built-in's body, concurrency, timeout
  and routes are discarded). The unmodified built-ins still run.
- **Keep the default body, change only the labels (or some routes).** Drop a
  file with `default: plan` in its front-matter; the body, concurrency, timeout
  and routes are inherited from the built-in, but every field you set
  explicitly wins. The file may not also contain an inline body — that
  combination is rejected as ambiguous.
- **Opt out entirely.** Set `defaultPrompts: false` in `config.yaml` and the
  built-ins are no longer merged in; the loop then fails to load unless you
  ship every prompt yourself.

The built-in prompt sources live in
[`internal/config/defaults/`](internal/config/defaults/) — copy one into
`prompts/` as a starting point for customization.

agentloop authenticates to the forge the same way the forge CLI does: a token from a
domain-specific environment variable (`GITHUB_TOKEN`/`GH_TOKEN`, `GITLAB_TOKEN`, `GITEA_TOKEN`,
`BITBUCKET_TOKEN`), a `FORGE_TOKEN` fallback, or forge's `~/.config/forge/config`. The token must be
able to create labels, set labels on issues and post comments. For coding prompts that open PRs the
token additionally needs push scope (`repo` / `write_repository` / equivalent); read-only access is
enough for prompts that only plan or comment. A user-written merge-style prompt that rebases and
force-pushes the PR branch needs the same push scope.

For manual issue-tracker interaction from the shell, install the `forge` CLI with
`go install github.com/git-pkgs/forge/cmd/forge@latest`.

The **agent** (the one named in `acpx-config`) authenticates with its own credentials, stored by
the agent CLI under the invoking user's `$HOME` (the exact path depends on the agent — Claude keeps
an OAuth token at `$HOME/.claude/.credentials.json` that it refreshes in place). agentloop does not
manage these. In the Kubernetes setup `$HOME` lives on the `loop-data` PVC so the credential
persists across Pod restarts and is shared with every worker Pod; see
[KUBERNETES.md § Agent authentication](KUBERNETES.md#agent-authentication) for which account is in
use, how to re-authenticate, and the personal-vs-work-account caveat.

Run agentloop as a long-lived process inside the cluster: `agentloop daemon` for the
webhook-receiving HTTP server + tick loop, or `agentloop scheduler` for a pure leader-election
scheduler without the Web UI.

```
agentloop daemon \
    --loop-dir /repo/loop --loop-data /data \
    --addr :8080 --interval 1h \
    --job-template agentloop-job-template
```

`--loop-dir` defaults to `./loop`. `--loop-data` defaults to
`${XDG_CACHE_HOME:-$HOME/.cache}/agentloop/<name>`, where `<name>` is the
absolute parent directory of the loop dir with the `$HOME` prefix stripped and
remaining slashes replaced by underscores. Example: a loop at
`/home/u/foo/loop` defaults its data dir to `/home/u/.cache/agentloop/foo`.
Pass `--loop-data` explicitly to override.

## Routing through OpenRouter

agentloop has no built-in OpenRouter knob — it does not call any LLM API
itself, it shells out to `acpx`, which shells out to the agent CLI named in
`acpx-config` (Claude Code, Codex, …). Each of those CLIs already lets you
redirect its requests at an alternative provider via two environment
variables, and [OpenRouter](https://openrouter.ai) exposes both an
Anthropic-compatible and an OpenAI-compatible endpoint, so switching is
configuration, not code.

Pick the route that matches the agent in `acpx-config`:

- **`agent: claude`** (Claude Code → OpenRouter, Anthropic-compatible path):
  ```sh
  export ANTHROPIC_BASE_URL=https://openrouter.ai/api/v1
  export ANTHROPIC_AUTH_TOKEN=<your-openrouter-key>   # NOT ANTHROPIC_API_KEY
  ```
- **`agent: codex`** (Codex → OpenRouter, OpenAI-compatible path):
  ```sh
  export OPENAI_BASE_URL=https://openrouter.ai/api/v1
  export OPENAI_API_KEY=<your-openrouter-key>
  ```

Choose the model via the agent's own `--model` flag in `promptArgs`:

```yaml
agent: claude
globalArgs: [--approve-all]
promptArgs: [--model, anthropic/claude-3.7-sonnet]   # any OpenRouter slug
```

The full slug catalogue lives at https://openrouter.ai/models. The slug
family must match the route: `anthropic/...` slugs for the `claude` agent's
Anthropic path, `openai/...` / `meta-llama/...` / etc. for the `codex`
agent's OpenAI path. Model fidelity for tool use varies — Claude Code's
edit/bash/diff tools assume Anthropic-style tool-use semantics, so models
that approximate them loosely can break a run. Stick to first-party
Anthropic and OpenAI slugs unless the loop is read-only (e.g. a planning
prompt that only emits markdown).

For local runs (`./run agentloop daemon`) the variables are inherited from
the launching shell. For Kubernetes deployments the variables go on the
worker Pod template — see [KUBERNETES.md § Routing through OpenRouter](KUBERNETES.md#routing-through-openrouter)
for the `Secret` + `envFrom` snippet. Either way, agentloop does not need to
be rebuilt or reconfigured: the same Job dispatch path that forwards the
worker template's existing environment (`internal/k8s/dispatcher.go`)
carries the OpenRouter variables through unchanged.

Set `account: openrouter` in `acpx-config` so the per-comment footer makes
the routing visible without grepping logs.

## Webhooks: skip the wait between ticks

The long-running modes (`agentloop daemon`, `agentloop scheduler`) tick on
their own interval *and* on forge webhook delivery. A webhook is both a
"wake the tick loop" signal and a "this is the loop / issue / PR that
just changed" hint — so a single comment on one repo triggers a tick for
that repo only, not a full scan over every configured loop (issue #556).
The safety-net interval (default `1h`) still runs as a backstop, scanning
every loop so a missed or duplicate delivery is harmless.

The default scheduled interval was lowered from 5 minutes to 1 hour because
webhooks now drive the responsive path: a labelled issue picks an agent
within seconds of the label move, a CI status change advances a CI-gated PR
right away, etc. Keep `--interval=1h` once webhooks are green — lowering it
just burns API quota without changing responsiveness. `scheduler` mode
(KUBERNETES.md) has no Web UI and therefore no webhook receiver; a busy
install in that mode can still pass `--interval=5m` for cadence.

To enable webhook receipt for a loop:

1. Add a webhook secret to the loop's `config.yaml`:

   ```yaml
   webhookSecret: "<a long random string, ≥ 16 chars>"
   # or, to keep the secret out of git:
   # webhookSecretEnv: AGENTLOOP_AGENTLOOP_HOOK_SECRET
   ```

2. Run `agentloop webhook info <loop> --base-url https://your.host` to print
   the URL, secret and event list to paste into the forge UI:

   ```
   $ agentloop webhook info agentloop --base-url https://agentloop.example.com
   URL:          https://agentloop.example.com/webhooks/agentloop
   Content type: application/json
   Secret:       <secret>
   Events to enable in the forge UI:
     - Issues (opened / labeled / unlabeled / edited / closed / reopened)
     - Issue comments
     - Pull requests / Merge requests (opened, synced, labeled, closed, merged)
     - Check runs, Check suites, Statuses, Workflow runs
       (Gitea / Forgejo: pick the equivalents your forge exposes;
        GitLab: enable Issue, Note, Merge Request and Pipeline events)
   ```

   You can also use `agentloop daemon`'s built-in auto-install: when
   `AGENTLOOP_WEBHOOK_SECRET` is set (the same daemon-wide secret hooks
   are signed with), the daemon registers a webhook against each loop's
   repo at startup pointing at `<--webhook-base-url>/webhooks/<loop>`. The
   `--webhook-base-url` flag defaults to the first `--origins` entry; the
   PAT the loop uses must have hook-admin scope on the repo. Verify in
   the forge UI under *Settings → Webhooks → Recent Deliveries* — a
   successful tick wake responds 202.

3. Register the webhook in the forge:
   - GitHub: *Settings → Webhooks → Add webhook*. Use the printed URL and
     secret, pick "application/json", and tick the listed events.
   - Gitea / Forgejo: *Settings → Webhooks → Add webhook → Gitea*. Same
     URL, secret, content type, events.
   - GitLab: *Settings → Webhooks*. Paste the secret into "Secret Token"
     (GitLab uses a plain shared-token compare, not HMAC), enable Issue,
     Note, Merge Request and Pipeline events.

agentloop ignores `push` / `fork` / `watch` events and answers the forge's
test "ping" delivery with HTTP 200 (no tick is queued) so the forge UI
reports a green test. Deliveries for the wrong repository are rejected with
HTTP 400.

`agentloop serve` (the read-only Web UI) is *not* a webhook receiver: its
`/webhooks/*` endpoint returns HTTP 503 because there is no tick loop to
wake. Point your forge at the URL of the `agentloop daemon` instance
instead.

## Running in Kubernetes

See [KUBERNETES.md](KUBERNETES.md) for how to run agentloop on a Kubernetes
cluster (k3s, GKE, AKS, EKS, Syself, …). agentloop is Kubernetes-only: the
long-running entrypoints fail fast outside a Pod.

## Tick summary

Each loop emits a one-line structured summary at the end of every tick — a
heartbeat that makes the leader Pod's logs greppable:

```
tick loop=agentloop input.loop/plan=2 input.loop/code=0 started=1 finished_ok=1 finished_fail=0 orphans=0 hung=0 quarantined=0 auto_cleaned=0 supervisor_notified=0
```

Keys:

- `loop=<name>`: the loop directory name.
- `input.<InputLabel>=<n>`: open issues seen carrying this prompt's InputLabel.
- `started=<n>`: agents successfully launched this tick.
- `finished_ok` / `finished_fail`: agents whose run completed this tick, by outcome.
- `orphans`: issues moved to `NeedSupervisor` because their `InProcessLabel` was removed externally.
- `hung`: issues moved to `NeedSupervisor` by the watchdog (run exceeded the prompt's `timeout`).
- `quarantined`: multi-`loop/*`-label issues moved to `NeedSupervisor` (genuinely ambiguous state).
- `auto_cleaned`: multi-`loop/*`-label issues whose only ambiguity was a stale `OutputLabel`, fixed in place. On GitHub the label timeline is consulted: an `OutputLabel` is only dropped when the live label was applied AFTER it. If the `OutputLabel` is the newer label (e.g. a freshly-finished plan run sitting next to a stale `loop/code`), the issue is `quarantined` instead so the fresh marker is not clobbered. Forges that do not expose per-label timestamps (Gitea / Forgejo / GitLab) fall back to the previous "always drop stale OutputLabels" behaviour.
- `supervisor_notified`: NeedSupervisor issues for which a notification was sent this tick (see "Supervisor notifications").
- `issue_updated`: successful runs that were resumed because the user updated the issue between start and finish (see "Pre-OutputLabel diff check").
- `ci_workflow_issues_created`: issues agentloop opened this tick to report a failing CI workflow (see "CI workflow failure tracking").
- `waiting`: issues skipped this tick because a declared "Depends on #N" dependency was still open or unreachable (see "Dependencies between issues").
- `idle_alerted`: `1` when this tick emitted a "pushme" idle warning, `0` otherwise (see "Idle alert (pushme)").
- `merged`: PRs merged by the auto-merge flow this tick (see "Auto-merge and `waiting-for-review`").
- `merge_conflict_fixes`: acpx sessions resumed by the auto-merge flow this tick to merge base into a PR branch and resolve a conflict.
- `waiting_for_review`: review-mode PRs flagged ready for review this tick (waiting-for-review label set).

## Metrics: `/metrics` and the Loop-health panel

Every tick already emits a structured log line (see "Tick summary"). Beyond
the log line, the long-running modes also expose the counters as Prometheus
metrics and on the Web UI:

- **`/metrics`** is served by `agentloop daemon` and `agentloop serve` at the
  same address as the Web UI. The endpoint speaks Prometheus text exposition
  format (`text/plain; version=0.0.4`). It is intentionally unauthenticated —
  scrapers do not carry session cookies — so bind the listener to localhost or
  front it with a TLS/auth proxy, the same way you would the rest of the UI.
- **Loop health card** — the dashboard renders a per-loop row with the same
  numbers (ticks, errors, started, OK, fail, merged, rate-limited, idle alerts,
  last tick + duration) so the question "is agentloop ticking?" is answerable
  at a glance without scraping.

Counters reset to zero on process restart. Prometheus handles that
transparently via `rate()` / `increase()`. The short-lived `cron`-style
one-shot invocation does not expose metrics because there is no HTTP listener
to scrape; use `daemon` (or `serve` if you only need the Web UI).

Metric names exposed (all `agentloop_*`):

- `agentloop_tick_started_total{loop}` and matching `_total` counters for
  every field of the tick summary (`finished_ok`, `finished_fail`, `orphans`,
  `hung`, `quarantined`, `auto_cleaned`, `ci_held`, `ci_passed`, `ci_failed`,
  `ci_relaunched`, `supervisor_notified`, `issue_updated`, `pr_feedback`,
  `ci_workflow_issues_created`, `rate_limited`, `waiting`, `idle_alerted`,
  `merged`, `merge_conflict_fixes`, `waiting_for_review`, `infra_retried`,
  `infra_escalated`).
- `agentloop_tick_input_total{loop,label}` — per-prompt InputLabel counts.
- `agentloop_tick_runs_total{loop}` / `agentloop_tick_errors_total{loop}` —
  count of ticks and of ticks that returned an error.
- `agentloop_tick_duration_seconds{loop}` (gauge) — last tick wall time.
- `agentloop_tick_last_finish_timestamp_seconds{loop}` (gauge) — Unix time of
  the most recent tick completion. Alert on `time() - this > <budget>` to
  catch a stalled loop.
- `agentloop_build_info{version,commit,go_version}` — value `1`.

Example alerts:

```promql
# More than zero failures over the last 15 minutes.
rate(agentloop_tick_finished_fail_total[15m]) > 0

# No tick completed in the last 30 minutes.
time() - agentloop_tick_last_finish_timestamp_seconds > 1800
```

## Inspecting state: `agentloop status`

`agentloop status` prints a read-only snapshot of every loop, derived entirely
from `loop-data/`. It does not contact the forge, so it works offline and never
modifies anything — useful for operators and for debugging stuck agents. For
each issue with a meta directory it reports:

- Whether the per-issue lock is live or stale (PID + match string).
- Which prompt owns the live lock (if recorded).
- The latest run directory and how long ago it started.
- The parsed result of that run (success / route / stopReason / error).
- The per-issue rate-limit count over the last hour (`N/10`).

The global lock state is reported once at the top.

### From outside the cluster: `agentloop cluster-status`

`agentloop status` reads `loop-data/` directly, so it only works inside the
leader Pod. `agentloop cluster-status` is the laptop-side counterpart: it
loads a kubeconfig the same way `kubectl` does (`--kubeconfig` →
`$KUBECONFIG` → `~/.kube/config`, with `--context` and `--namespace`
overrides), resolves the leader Pod via its coordination Lease, and fetches
the same numbers over the API server's pod-proxy subresource.

```
agentloop cluster-status            # human table
agentloop cluster-status --json      # raw JSON for jq
agentloop cluster-status -n my-ns --context staging
```

The command needs `get` on `coordination.k8s.io/v1.Leases` and `pods`, plus
`get` on the `pods/proxy` subresource — the same RBAC the recommended
manifest already grants the operator. It works with client-cert kubeconfigs
**and** exec-plugin / OIDC ones (EKS/GKE/AKS) because the kubeconfig loader
goes through `clientcmd` (see #269).

## Web UI: `agentloop serve` + `agentloop passkey`

`agentloop serve` runs a small HTTP server: the JSON `/auth/*` endpoints used
by the WebAuthn flow, the `/api/v1` surface, the `/webhooks/<loop>` receiver,
and the `/metrics` exposition.

```
agentloop serve --addr 127.0.0.1:8080 --rp-id localhost
```

### Single-page app

A Svelte single-page app is embedded in the binary and served from `/` (with
content-hashed assets at `/assets/*`) by `agentloop serve` and
`agentloop daemon` whenever a bundle is embedded. No flag or env var gates
it any more (issue #477); a developer `go build` without first running the
Vite build leaves `/` unrouted and logs a warning at startup.

The app gives a dashboard (loop health, live over the SSE stream), a per-loop
issue list, and an issue detail page where common transitions (move to a
prompt's state, mark/clear urgent, abandon) and feedback comments are buttons
— each executed with the user's connected forge token (see "Connect your
forge account" above). A "picked up — agent is on it" toast appears the
instant a comment is accepted.

Developing it: `pnpm install` then `pnpm run build:spa` rebuilds the bundle
into `internal/webui/spa/dist` (committed, so a plain `go build` ships it);
`task build:spa` wraps both, and CI fails if the committed bundle drifts from
source. For a live dev loop, run `agentloop serve` on `:8080` and
`pnpm exec vite` (the dev server proxies `/api` and `/auth` to it).

### Authentication: passkeys, approved out-of-band

Sign-in uses WebAuthn passkeys (FIDO2). Registration is split across two
steps to keep an attacker from creating an account just because they can
reach the server:

1. The user opens the SPA, picks a username on the **Register** tab and
   creates a passkey in their browser. (Under the hood the page runs the
   WebAuthn ceremony against `POST /auth/register/begin` and
   `POST /auth/register/finish`.) The server stores the result under
   `loop-data/webui/pending/<username>.json` — the passkey cannot log in
   yet.
2. The operator approves the registration on the same machine:

   ```
   agentloop passkey list
   agentloop passkey approve <username>
   ```

   That moves the record to `loop-data/webui/users/<username>.json`.
3. The user returns to the SPA's **Sign in** tab and authenticates with the
   passkey (`POST /auth/login/begin` + `POST /auth/login/finish`); the
   server then sets the `agentloop_session` cookie.

Sub-commands:

| Command                            | Effect                                              |
|---|---|
| `agentloop passkey list`           | Show pending registrations and approved users       |
| `agentloop passkey approve <name>` | Promote a pending registration to an approved user  |
| `agentloop passkey reject <name>`  | Discard a pending registration                      |
| `agentloop passkey delete <name>`  | Remove an approved user (rotate credentials)        |

`--loop-dir` and `--loop-data` default the same way as `agentloop daemon`
(see "Running" above): `--loop-data` is derived from `XDG_CACHE_HOME` and the
loop dir's parent when not given explicitly.

### Connect your forge account

The interactive UI lets a signed-in user drive common issue transitions
(plan-done → code, mark urgent, abandon) and post feedback comments as **a
single API call** instead of fiddling with labels by hand. Every such
mutation is executed with the *user's own* forge credentials, so the comment
or relabel shows up authored by the real user on GitHub/Gitea — never by the
bot account the daemon polls with.

Authentication is two independent layers:

1. **Who may open the UI** — the passkey session above (`agentloop_session`
   cookie). Unchanged.
2. **What forge identity the user acts as** — a Personal Access Token (PAT)
   the user connects once after signing in. The token is verified against the
   forge's current-user endpoint, the resolved forge login is recorded, and
   the token is stored **AES-256-GCM encrypted** under the daemon-wide
   `AGENTLOOP_TOKEN_ENC_KEY` at `loop-data/webui/forge/<username>.json`. The
   plaintext is never logged or echoed back.

Minting the PAT:

- **GitHub** — *Settings → Developer settings → Personal access tokens*. A
  classic token needs the `repo` scope (a read-only `public_repo` token
  cannot move labels or comment); a fine-grained token needs *Issues:
  read & write* and *Pull requests: read & write* on the target repo.
- **Gitea / Forgejo / Codeberg** — *Settings → Applications → Generate New
  Token* with the `issue` and `repository` scopes.

Connecting and inspecting it (until the SPA lands, drive the JSON endpoints
directly):

```sh
# Connect (or replace) your token.
curl -b cookies.txt -X PUT https://agentloop.example.com/api/v1/me/forge \
  -H 'content-type: application/json' \
  -d '{"provider":"github","domain":"github.com","token":"ghp_..."}'

# See the connected identity (token never returned).
curl -b cookies.txt https://agentloop.example.com/api/v1/me

# Disconnect.
curl -b cookies.txt -X DELETE https://agentloop.example.com/api/v1/me/forge
```

Authorization: the resolved forge login must appear in the target loop's
`usernames` allowlist, otherwise the action returns `403`. A user who has not
connected a token yet gets `409 {"code":"forge-not-connected"}` from the
action endpoints, which the UI uses to prompt for one.

The encryption key is required for this feature: set
`AGENTLOOP_TOKEN_ENC_KEY` (base64 of 32 random bytes,
`openssl rand -base64 32`) in the daemon's environment — see KUBERNETES.md
"Auth handover". With it unset, `PUT /api/v1/me/forge` returns `400` and the
action endpoints are unreachable. Rotating the key invalidates every stored
token; users simply reconnect.

### Flags

| Flag         | Default              | Notes                                                       |
|---|---|---|
| `--addr`      | `127.0.0.1:8080`      | TCP listen address                                          |
| `--rp-id`     | `localhost`           | WebAuthn Relying Party ID (effective domain, no scheme)     |
| `--rp-name`   | `AgentLoop`           | Shown by the platform's passkey UI                          |
| `--origins`   | derived from `--addr` | Comma-separated list of allowed browser origins             |
| `--loop-dir`  | `loop`                    | Config directory                                            |
| `--loop-data` | derived from `--loop-dir` | Runtime data directory (`$XDG_CACHE_HOME/agentloop/<name>`) |

For anything other than localhost, run the server behind a TLS-terminating
reverse proxy: WebAuthn refuses non-HTTPS origins (other than `localhost`).
Set `--rp-id` to the public hostname and `--origins` to the HTTPS URL.
