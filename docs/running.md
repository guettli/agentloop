# Running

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

## Scaffold a new loop

```
agentloop init https://github.com/OWNER/REPO
```

This writes `loop/REPO/config.yaml`, `acpx-config` and an empty
`prompts/` directory — the built-in `plan`/`code` prompts run out of the
box. A complete example is in
[`example/loop/`](https://github.com/guettli/agentloop/tree/main/example/loop).

The daemon reads its repo configuration from a SQLite database, not
from the on-disk tree (issue #687). Load the scaffolded directory into
that database with:

```
agentloop config import loop/
```

Alternatively, add the repo through the Web UI's "add repo" flow —
which writes into the same database — and skip the on-disk scaffold
entirely.

## Authentication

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
deploy key instead — see [Deployment](/docs/deployment) "SSH deploy-key
alternative (issue #603)". The forge API token is still required either
way.

[forge]: https://github.com/git-pkgs/forge

## On Kubernetes

AgentLoop is Kubernetes-only: `daemon` and `scheduler` refuse to start
outside a Pod. See [Deployment](/docs/deployment) for image, RBAC, the
worker Job template, the shared `loop-data` PVC, and how to authenticate
the agent CLI.

## Webhooks

The long-running modes tick on their configured interval **and** on
forge webhooks — a labelled issue picks an agent within seconds. The
daemon signs and verifies deliveries with the `AGENTLOOP_WEBHOOK_SECRET`
env var (set on the Deployment via `agentloop-secrets`); an optional
per-loop `webhook_secret` in the config DB overrides it for a single
loop. On providers without auto-install, run `agentloop webhook info
<loop> --base-url https://your.host` to print the URL, secret and
events to register in the forge UI. See [Deployment](/docs/deployment)
"The webhook secret, end to end" for the full resolution order.
