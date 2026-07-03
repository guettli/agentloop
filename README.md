# AgentLoop

You create issues, agents do it.

AgentLoop is a Go service that watches an issue tracker (GitHub, GitLab,
Forgejo, Gitea, Bitbucket) for labelled issues, dispatches an AI agent
(Claude, Codex, Gemini, …) for each one, and hands the result back as an
updated issue body or a pull request. Trust is anchored on the issue
author allowlist: only issues filed by a configured user are picked up.

## Big picture

```
                labels, comments, PRs      Job dispatch
    ┌─────────┐  ◀───────────────────    ┌────────────┐  ──────▶  ┌─────────────┐
    │  Forge  │                          │  daemon /  │           │ worker Pod  │
    │(issues) │  ─────── webhook ─────▶  │ scheduler  │           │   acpx +    │
    └─────────┘                          │  (leader)  │  ◀──────  │   agent CLI │
                                         └────────────┘           └─────────────┘
                                                     output.json via shared PVC
```

Each tick the leader:
1. finds open issues carrying a prompt's `InputLabel` (e.g. `loop/plan`),
2. moves each to the `InProcessLabel`,
3. dispatches a worker Pod that runs `acpx` against the configured agent,
4. reads the run's JSON output, posts it back as a comment or PR, and
5. moves the issue to the `OutputLabel` — or to `NeedSupervisor` on failure.

The service runs on Kubernetes; per-issue work runs in short-lived
`batch/v1.Job` worker Pods. See [KUBERNETES.md](KUBERNETES.md) for the
deployment model.

## Components

- **agentloop** — this Go binary. Runs as a long-lived Kubernetes
  Deployment (`agentloop daemon` or `agentloop scheduler`), ticks on an
  interval and on forge webhooks, and dispatches per-issue worker Jobs.
- **[forge](https://github.com/git-pkgs/forge)** — the Go library
  agentloop uses to talk to any issue tracker behind a single interface
  (labels, issues, comments, PRs). No forge-specific branches in the loop
  code.
- **[acpx](https://github.com/openclaw/acpx)** — the CLI agentloop
  launches to talk to an agent. Abstracts over agent providers (Claude,
  Codex, Gemini, …), owns the persistent session store at
  `~/.acpx/sessions/`, and emits machine-readable JSON that agentloop
  parses after the run.
- **Agent** — the AI assistant that does the actual work. Picked per
  loop in `acpx-config` and invoked via `acpx <agent> …`. The agent
  reads only the issue title + body (never comments), so the trust
  boundary stays at the issue author.
- **Prompt** — a markdown file under `loop/REPO/prompts/` (or one of the
  built-ins embedded in the binary). Its YAML front-matter declares the
  three labels (`InputLabel`, `InProcessLabel`, `OutputLabel`),
  concurrency, timeout, restart / CI-fix budgets and any routes.
- **Loop** — one repository's config + runtime state: one
  `loop/REPO/config.yaml` on disk plus its matching `loop-data/REPO/`.
  Each loop is ticked concurrently.

## Directory layout

Config and runtime state are kept apart:

```
loop/                                  # config — commit to your deployment repo
  REPO-NAME/
    config.yaml                        # repoURL, usernames, headBranch, …
    acpx-config                        # selects the agent and its flags
    prompts/                           # optional — override built-in plan/code
      some-name.md
loop-data/                             # runtime state — not tracked
  agentloop.lock                       # global lock
  REPO-NAME/
    clone-cache/                       # shared clone, seed for per-issue clones
    issues/
      NNNN/                            # per-issue clone (agent works here)
      NNNN.meta/                       # lock, counters, snapshots
        run-XXXX/                      # one directory per agent run
```

`loop-data/` defaults to `${XDG_CACHE_HOME:-$HOME/.cache}/agentloop/<name>`
(where `<name>` is derived from the loop dir's parent); override with
`--loop-data`.

`config.yaml` has a JSON Schema at `api/config.schema.json`. Editors with
[yaml-language-server][yls] get inline completion and validation via
this header (added automatically by `agentloop init`):

```yaml
# yaml-language-server: $schema=https://raw.githubusercontent.com/guettli/agentloop/main/api/config.schema.json
```

[yls]: https://github.com/redhat-developer/yaml-language-server

## Label state machine

Every issue AgentLoop handles carries at most **one** `loop/*` label at
a time — that label is the issue's state. A transition removes the
current label and adds the next one:

```
loop/plan              (InputLabel — selected, waiting for an agent)
   │  agent starts → move
loop/plan-in-process   (InProcessLabel — an agent is working)
   │  success → move                     │  failure → escalate
loop/plan-done         (OutputLabel)     │  add NeedSupervisor
                                         │  (loop/* preserved as a breadcrumb)
```

`NeedSupervisor` is the escalation label. Any issue carrying it is
globally excluded until a human removes it; agentloop then restores the
issue's `InputLabel` and dispatches a fresh agent.

AgentLoop enforces `loop/*` uniqueness itself (most forges have no
mutually-exclusive label groups). Missing labels are created on first
run.

### Built-in `plan` and `code` prompts

The default workflow is embedded in the binary:

| Prompt | InputLabel  | OutputLabel      | CI gate                | Concurrency |
|--------|-------------|------------------|------------------------|-------------|
| plan   | `loop/plan` | `loop/plan-done` | —                      | >1          |
| code   | `loop/code` | `loop/code-done` | `loop/code-ci-pending` | 1           |

A human adds `loop/plan` to an issue. The plan agent writes an
implementation plan into a managed block at the top of the issue body,
then moves it to `loop/plan-done`. The human reviews (leaving comments
is enough — they are forwarded on the next tick), then adds `loop/code`.
The code agent opens a PR; the CI gate holds the issue in
`loop/code-ci-pending` until CI on that PR is green, resuming the agent
to fix failures along the way.

Drop a file in `prompts/` to override or extend the built-ins; see
[`internal/config/defaults/`](internal/config/defaults/) for the built-in
sources.

## Running

Install dependencies pinned by the repo:

- Go — version from `go.mod` (https://go.dev/dl/).
- `pnpm` — for `acpx` (https://pnpm.io/installation).
- `task` — https://taskfile.dev/installation/.

```
task check          # gofmt + go vet + golangci-lint + go test
task build          # build ./...
task install-acpx   # materializes node_modules/.bin/acpx
```

`./run task …` wraps the same commands in `direnv exec` so `.env` is
loaded and `node_modules/.bin` is on PATH.

Scaffold a new loop:

```
agentloop init https://github.com/OWNER/REPO
```

This writes `loop/REPO/config.yaml`, `acpx-config` and an empty
`prompts/` directory — the built-in `plan`/`code` prompts run out of the
box. A complete example is in [`example/loop/`](example/loop/).

AgentLoop authenticates to the forge the same way [`forge`][forge] does:
a domain-specific env var (`GITHUB_TOKEN`, `GITLAB_TOKEN`, …), a
`FORGE_TOKEN` fallback, or `~/.config/forge/config`. Coding prompts
additionally need push scope. The agent CLI signs in with its own
credentials, stored under `$HOME` (on the shared PVC in Kubernetes so
they survive Pod restarts).

Git clone/fetch/push authenticates through the same token by default (a
per-clone `credential.helper` that calls back into `agentloop
git-credential`). Operators of private-repo fleets who prefer keeping
the agentloop binary out of the git auth path can switch git to an SSH
deploy key instead — see [KUBERNETES.md](KUBERNETES.md) "SSH deploy-key
alternative (issue #603)". The forge API token is still required either
way.

[forge]: https://github.com/git-pkgs/forge

### On Kubernetes

AgentLoop is Kubernetes-only: `daemon` and `scheduler` refuse to start
outside a Pod. See [KUBERNETES.md](KUBERNETES.md) for image, RBAC, the
worker Job template, the shared `loop-data` PVC, and how to authenticate
the agent CLI.

### Webhooks

The long-running modes tick on their configured interval **and** on
forge webhooks — a labelled issue picks an agent within seconds. Set
`webhookSecret` (or `webhookSecretEnv`) in `config.yaml` and run
`agentloop webhook info <loop> --base-url https://your.host` to print
the URL, secret and events to register in the forge UI.

## Features

Configuration for each of these lives on the prompt front-matter or on
`config.yaml` — see `api/config.schema.json` for the full field list, and
[KUBERNETES.md](KUBERNETES.md) for anything cluster-side:

- **CI gate** (`ciGateLabel`) — hold a successful code run until CI on
  its PR is green; resume the same acpx session to fix CI failures
  (`maxCIFixes`).
- **Auto-merge and `waiting-for-review`** — heal a code PR (fix CI,
  merge base on conflict) and either auto-merge on the `automerge`
  marker or flag it `waiting-for-review`.
- **Stacked PRs** (`Depends on #N`) — stack a child PR on an open
  parent PR's branch and retarget it once the parent merges.
- **Routing** (`routes:`) — let the agent pick the next label itself
  by emitting `<!-- loop-route: <token> -->`.
- **Crash recovery** — a mid-run acpx crash is transparently resumed
  against the same session (`maxRestarts`, `maxInfraRetries`,
  `maxTimeouts` — each budget independent).
- **Mid-run diff check** — if the user edits the issue while the agent
  runs, the same session is resumed with the diff (`maxIssueUpdates`).
- **Rate limit** — per-issue ceiling (default 10 starts/hour) via
  `rateLimitWindow` / `rateLimitMax`.
- **Dependencies** — `Depends on #N` in an issue body blocks it until
  the referenced issue closes; a managed reverse-deps block on the
  parent lists everything waiting on it.
- **CI workflow failure tracking** — each tick opens a `loop/code`
  issue for every failing GitHub Actions workflow.
- **Supervisor notifications** and **idle / stuck alerts** — one-line
  messages via [shoutrrr](https://containrrr.dev/shoutrrr/) URLs on
  every `NeedSupervisor` escalation, on an idle loop, or on an
  unexplained zero-starts tick.
- **OpenRouter** — no code change; export `ANTHROPIC_BASE_URL` /
  `OPENAI_BASE_URL` on the worker Pod.

### Inspecting state

- `agentloop status` — read-only snapshot of every loop, derived from
  `loop-data/`. Works offline, only inside the leader Pod.
- `agentloop cluster-status` — the laptop-side counterpart. Loads a
  kubeconfig, resolves the leader Pod, fetches the same numbers over
  the API server's pod-proxy.
- `/metrics` — Prometheus text exposition on `daemon`/`serve`. Every
  tick summary key is exposed as `agentloop_tick_*_total{loop}`.

### Web UI

`agentloop serve` (or `agentloop daemon`) ships a Svelte SPA embedded in
the binary at `/`: a dashboard of loop health over SSE, per-issue
transitions and feedback comments as buttons. Sign-in is a WebAuthn
passkey approved out-of-band by the operator
(`agentloop passkey approve <name>`). Each signed-in user connects
their own forge PAT so mutations are attributed to the real user rather
than the daemon's bot account (`AGENTLOOP_TOKEN_ENC_KEY` is required to
store PATs).

## Recommendations

- Run AgentLoop in a **separate user account** — the agent has shell
  access inside the worker Pod.
- Set `usernames:` conservatively; it is the trust boundary.
- Keep coding prompts at `concurrency: 1` and prefer letting normal PR
  review / auto-merge handle conflicts.
- Wire up webhooks; keep `--interval=1h` as a backstop.
