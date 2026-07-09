# Concepts

## Components

- **agentloop** — the Go binary. Runs as a long-lived Kubernetes
  Deployment (`agentloop daemon` or `agentloop scheduler`), ticks on an
  interval and on forge webhooks, and dispatches per-issue worker Jobs.
- **[forge](https://github.com/git-pkgs/forge)** — the Go library
  agentloop uses to talk to any issue tracker behind a single interface
  (labels, issues, comments, PRs). No forge-specific branches in the
  per-repo code.
- **[acpx](https://github.com/openclaw/acpx)** — the CLI agentloop
  launches to talk to an agent. Abstracts over agent providers (Claude,
  Codex, Gemini, …), owns the persistent session store at
  `~/.acpx/sessions/`, and emits machine-readable JSON that agentloop
  parses after the run.
- **Agent** — the AI assistant that does the actual work. Picked per
  repo in `acpx-config` and invoked via `acpx <agent> …`. The agent
  reads the issue title, body and comments, but only comments authored
  by the `usernames` / `botUsernames` allowlist are forwarded — random
  commenters (and agentloop's own automated notes) are filtered out —
  so the trust boundary stays at the issue-author allowlist.
- **Prompt** — a markdown file under `repo/REPO/prompts/` (or one of the
  built-ins embedded in the binary). Its YAML front-matter declares the
  three labels (`InputLabel`, `InProcessLabel`, `OutputLabel`),
  concurrency, timeout, restart / CI-fix budgets and any routes.
- **Repo** — one repository's config + runtime state: one
  `repo/REPO/config.yaml` on disk plus its matching `repo-data/REPO/`.
  Each repo is ticked concurrently.

## Directory layout

Config and runtime state are kept apart:

```
repo/                                  # config — commit to your deployment repo
  REPO-NAME/
    config.yaml                        # repoURL, usernames, headBranch, …
    acpx-config                        # selects the agent and its flags
    prompts/                           # optional — override built-in plan/code
      some-name.md
repo-data/                             # runtime state — not tracked
  agentloop.lock                       # global lock
  REPO-NAME/
    clone-cache/                       # shared clone, seed for per-issue clones
    issues/
      NNNN/                            # per-issue clone (agent works here)
      NNNN.meta/                       # lock, counters, snapshots
        run-XXXX/                      # one directory per agent run
```

`repo-data/` defaults to `${XDG_CACHE_HOME:-$HOME/.cache}/agentloop/<name>`
(where `<name>` is derived from the repo dir's parent); override with
`--repo-data`.

## Config schema

`config.yaml` has a JSON Schema at
[`api/config.schema.json`](https://github.com/guettli/agentloop/blob/main/api/config.schema.json).
Editors with [yaml-language-server][yls] get inline completion and
validation via this header (added automatically by `agentloop init`):

```yaml
# yaml-language-server: $schema=https://raw.githubusercontent.com/guettli/agentloop/main/api/config.schema.json
```

[yls]: https://github.com/redhat-developer/yaml-language-server
