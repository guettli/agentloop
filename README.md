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
    Daemon["daemon<br/>(leader)"]
    Worker["worker Pod<br/>acpx + agent CLI"]

    Daemon -->|"labels, comments, PRs"| Forge
    Forge -->|"webhook"| Daemon
    Daemon -->|"Job dispatch"| Worker
    Worker -->|"output.json via RunStore gRPC"| Daemon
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

## Self-hosting

AgentLoop runs in your own Kubernetes cluster. `agentloop daemon` refuses to
start outside a Pod. A single-node k3s is enough:

1. Edit [`contrib/k8s/agentloop.yaml`](contrib/k8s/agentloop.yaml) (the
   forge token in the Secret) and `kubectl apply` it.
2. Add a repo through the Web UI and
   [authenticate the agent](KUBERNETES.md#agent-authentication).

Telemetry (an OTLP gateway, ClickHouse for the CI trace viewer, VictoriaMetrics
for the forge-API usage panel) is optional;
without it the daemon logs a warning and those views are off.

[KUBERNETES.md](KUBERNETES.md) has the walkthrough ("Quickstart on k3s") and
the full deployment model.

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md): no CLA, commits are signed off
(DCO). Coding guidelines for humans and agents are in [AGENTS.md](AGENTS.md).
Report security problems privately, as described in [SECURITY.md](SECURITY.md).

## License

[MIT](LICENSE).
