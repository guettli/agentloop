# Features

Configuration for each of these lives on the prompt front-matter or on
the loop config — both stored in the config DB and editable via the
Web UI, or authored as `loop/<name>/config.yaml` + `prompts/*.md` and
loaded with `agentloop config import`. See
[`api/config.schema.json`](https://github.com/guettli/agentloop/blob/main/api/config.schema.json)
for the full field list of the import format, and
[Deployment](/docs/deployment) for anything cluster-side:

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

## Inspecting state

- `agentloop status` — read-only snapshot of every loop, derived from
  `loop-data/`. Works offline, only inside the leader Pod.
- `agentloop cluster-status` — the laptop-side counterpart. Loads a
  kubeconfig, resolves the leader Pod, fetches the same numbers over
  the API server's pod-proxy.
- `/metrics` — Prometheus text exposition on `daemon`/`serve`. Every
  tick summary key is exposed as `agentloop_tick_*_total{loop}`.
