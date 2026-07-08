# Overview

**You create issues, agents do it.**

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
`batch/v1.Job` worker Pods. See [Deployment](/docs/deployment) for the
deployment model.

## Where to go next

- **[Concepts](/docs/concepts)** — the components (agentloop, forge, acpx,
  the agent), what a *loop* and a *prompt* are, and the on-disk layout.
- **[Label state machine](/docs/label-state-machine)** — how an issue moves
  through `loop/*` labels, and the built-in `plan` / `code` workflow.
- **[Running](/docs/running)** — build, scaffold a loop, authenticate, and
  wire webhooks.
- **[Features](/docs/features)** — CI gate, auto-merge, stacked PRs, crash
  recovery, rate limits, and how to inspect live state.
- **[Web UI](/docs/web-ui)** — the embedded dashboard.
- **[Deployment](/docs/deployment)** — the full Kubernetes model (image,
  RBAC, worker Job template, shared PVC, agent auth).
