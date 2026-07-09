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
- **Prompt** — a record in the config DB carrying a YAML front-matter
  block and a markdown body. The front-matter declares the three labels
  (`InputLabel`, `InProcessLabel`, `OutputLabel`), concurrency, timeout,
  restart / CI-fix budgets and any routes. Prompts are edited via the
  Web UI or authored as `repo/REPO/prompts/*.md` files and loaded with
  `agentloop config import`; built-in `plan` / `code` prompts are
  embedded in the binary.
- **Repo** — one repository's config + runtime state: one row-set in the
  config DB (`config.db`) plus its matching `repo-data/REPO/` runtime
  state. Each repo is ticked concurrently.

## Where configuration lives

The daemon and scheduler read all repo configuration from a single
SQLite database at `--config-db` (default `/data/config.db` in a Pod,
`$XDG_CONFIG_HOME/agentloop/config.db` off-cluster). This is the sole
runtime source of truth — the v1 file loader was removed (issue #687).

There are two ways to populate it:

- **Web UI** — the embedded dashboard's "add repo" flow (issue #700)
  writes directly into the DB.
- **Import from a `repo/` tree** — `agentloop init` scaffolds an
  on-disk layout, and `agentloop config import repo/` loads every
  `repo/*/` directory into the DB. `agentloop config export repo/`
  reverses it for backup or `git`-tracked config.

## Directory layout

Runtime state and the (optional) import-format layout are kept apart:

```
repo/                                  # import/export format — commit to your deployment repo
  REPO-NAME/
    config.yaml                        # repoURL, usernames, headBranch, …
    acpx-config                        # selects the agent and its flags
    prompts/                           # optional — override built-in plan/code
      some-name.md
config.db                              # config DB — the daemon's source of truth
                                       # (default: /data/config.db in a Pod;
                                       # $XDG_CONFIG_HOME/agentloop/config.db off-cluster)
repo-data/                             # runtime state — not tracked
  agentloop.lock                       # global lock
  REPO-NAME/
    clone-cache/                       # shared clone, seed for per-issue clones
    issues/
      NNNN/                            # per-issue clone (agent works here)
      NNNN.meta/                       # lock, counters, snapshots
        run-XXXX/                      # one directory per agent run
```

The `repo/` tree above is only touched by `agentloop init`,
`agentloop config import` and `agentloop config export`; the daemon
never reads it. `repo-data/` defaults to
`${XDG_CACHE_HOME:-$HOME/.cache}/agentloop/<name>`; override with
`--repo-data`.

## Config schema

The `repo/REPO/config.yaml` import format has a JSON Schema at
[`api/config.schema.json`](https://github.com/guettli/agentloop/blob/main/api/config.schema.json).
Editors with [yaml-language-server][yls] get inline completion and
validation via this header (added automatically by `agentloop init`):

```yaml
# yaml-language-server: $schema=https://raw.githubusercontent.com/guettli/agentloop/main/api/config.schema.json
```

[yls]: https://github.com/redhat-developer/yaml-language-server
