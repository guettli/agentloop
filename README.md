# AgentLoop

**You create issues, agents do it.**

AgentLoop is a Go service that watches an issue tracker (GitHub, GitLab,
Forgejo, Gitea, Bitbucket) for labelled issues, dispatches an AI agent
(Claude, Codex, Gemini, …) for each one, and hands the result back as an
updated issue body or a pull request. Trust is anchored on the issue
author allowlist: only issues filed by a configured user are picked up.

```mermaid
flowchart TD
    Forge["Forge<br/>(issues)"]
    Daemon["daemon / scheduler<br/>(leader)"]
    Worker["worker Pod<br/>acpx + agent CLI"]

    Daemon -->|"labels, comments, PRs"| Forge
    Forge -->|"webhook"| Daemon
    Daemon -->|"Job dispatch"| Worker
    Worker -->|"output.json via shared PVC"| Daemon
```

## Documentation

Full docs live at **<https://agentloop.thomas-guettler.de/docs>** and are
authored as markdown under [`docs/`](docs/):

- [Overview](docs/overview.md) — what AgentLoop is and the tick lifecycle.
- [Concepts](docs/concepts.md) — components, repos, prompts, on-disk layout.
- [Label state machine](docs/label-state-machine.md) — `loop/*` states and
  the built-in `plan` / `code` workflow.
- [Running](docs/running.md) — build, scaffold a repo, authenticate, webhooks.
- [Features](docs/features.md) — CI gate, auto-merge, stacked PRs, and more.
- [Web UI](docs/web-ui.md) — the embedded dashboard.
- [Observability](docs/otel.md) — logs, metrics and traces over OTLP; the
  CI trace viewer; health probes.
- [Dev environment](docs/dev-environment.md) — how the worker Pod
  picks up your repo's toolchain (devcontainer today;
  setup script planned).
- [Deployment](KUBERNETES.md) — the full Kubernetes model.

## Quick start

Every repo lives in a single SQLite `config.db` that the daemon reads
directly — the file-based `repo/*/config.yaml` layout was removed in
issue #839. Provision repos through the embedded Web UI's **Add repo**
flow (see [Web UI](docs/web-ui.md)), or, for automation, `agentloop repo
add` / `POST /api/v1/repos` (see [API](docs/api.md)); the built-in
`plan`/`code` prompts run out of the box. Then add `loop/plan` to an
issue and AgentLoop takes it from there. See [Running](docs/running.md)
for the rest.

AgentLoop is Kubernetes-only: `daemon` and `scheduler` refuse to start
outside a Pod. See [Deployment](KUBERNETES.md) for the deployment model.

## Contributing

Guidelines for humans and agents are in [AGENTS.md](AGENTS.md). Build,
test and lint run through [Task](https://taskfile.dev):

```
task check          # gofmt + go vet + golangci-lint + go test
task build          # build ./...
```

Licensed under the terms in [LICENSE](LICENSE).
