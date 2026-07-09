# Overview

**You create issues, agents do it.**

AgentLoop is a service that watches an issue tracker (GitHub, Forgejo,
Gitea) for labelled issues, dispatches an AI agent (Claude, Codex, …)
for each one, and hands the result back as an updated issue body or a
pull request. Trust is anchored on the issue author allowlist: only
issues filed by configured users are picked up.

## Big picture

```mermaid
flowchart TD
    User(["User"])
    GitHub["GitHub<br/>(issues)"]
    Daemon["daemon / scheduler<br/>(leader)"]
    Worker["worker Pod<br/>agent CLI"]

    User -->|"files issues"| GitHub
    Daemon -->|"labels, comments, PRs"| GitHub
    GitHub -->|"webhook"| Daemon
    Daemon -->|"Job dispatch"| Worker
    Worker -->|"output.json via shared PVC"| Daemon
```

Each tick the leader:

1. finds open issues carrying a prompt's `InputLabel` (e.g. `loop/plan`),
2. moves each to the `InProcessLabel`,
3. dispatches a worker Pod that runs the configured agent,
4. reads the run's JSON output, posts it back as a comment or PR, and
5. moves the issue to the `OutputLabel` — or to `NeedSupervisor` on failure.

Merging PRs is up to the user, except when the `automerge` label is set.

The service runs on Kubernetes; per-issue work runs in short-lived
`batch/v1.Job` worker Pods. See [Deployment](/docs/deployment) for the
deployment model.

## Where to go next

- **[Concepts](/docs/concepts)** — the components (agentloop, forge, acpx,
  the agent), what a *repo* and a *prompt* are, and the on-disk layout.
- **[Label state machine](/docs/label-state-machine)** — how an issue moves
  through `loop/*` labels, and the built-in `plan` / `code` workflow.
- **[Running](/docs/running)** — build, scaffold a repo, authenticate, and
  wire webhooks.
- **[Features](/docs/features)** — CI gate, auto-merge, stacked PRs, crash
  recovery, rate limits, and how to inspect live state.
- **[Web UI](/docs/web-ui)** — the embedded dashboard.
- **[Deployment](/docs/deployment)** — the full Kubernetes model (image,
  RBAC, worker Job template, shared PVC, agent auth).
