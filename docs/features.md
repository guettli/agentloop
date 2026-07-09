# Features

Configuration for each of these lives on the prompt front-matter or on
the repo config — both stored in the config DB and editable via the
Web UI, or authored as `repo/<name>/config.yaml` + `prompts/*.md` and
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
  every `NeedSupervisor` escalation, on an idle repo, or on an
  unexplained zero-starts tick. See
  [Supervisor notifications](#supervisor-notifications) below.
- **OpenRouter** — no code change; export `ANTHROPIC_BASE_URL` /
  `OPENAI_BASE_URL` on the worker Pod.

## Supervisor notifications

The **Supervisor notify URLs** field on a repo's *Alerts* section (Web
UI) is a comma-separated list of
[shoutrrr](https://containrrr.dev/shoutrrr/) URLs. Each URL targets one
delivery channel (Slack, Telegram, SMTP, generic webhook, …); a single
event fans out to every configured channel.

Notifications fire when:

- an issue is observed carrying the `NeedSupervisor` label for the
  first time (an agent asked a human to take over),
- no agent has been started on the repo for at least the *idle alert
  window* (default 6h; 0 disables), or
- input issues are visible but no agent starts and no counter
  explains the zero for at least the *stuck alert window* (default
  30m; 0 disables — this is the credential-outage detector).

Example URLs (see the
[shoutrrr documentation](https://containrrr.dev/shoutrrr/) for the full
syntax of each service):

- Slack — `slack://token-a/token-b/token-c`
- Telegram — `telegram://token@telegram?chats=@channel`
- SMTP — `smtp://user:pass@host:port/?from=a@example.com&to=b@example.com`
- Generic webhook — `generic://example.com/hook`

URLs are validated when the repo is saved: a malformed URL is rejected
so the misconfiguration surfaces at edit time rather than on the first
event.

## Inspecting state

- `agentloop status` — read-only snapshot of every repo, derived from
  `repo-data/`. Works offline, only inside the leader Pod.
- `agentloop cluster-status` — the laptop-side counterpart. Loads a
  kubeconfig, resolves the leader Pod, fetches the same numbers over
  the API server's pod-proxy.
- `/metrics` — Prometheus text exposition on `daemon`/`serve`. Every
  tick summary key is exposed as `agentloop_tick_*_total{loop}`.
