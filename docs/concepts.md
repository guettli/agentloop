# Concepts

## Components

- **agentloop** — the service. Runs as a long-lived process
  (`agentloop daemon`), ticks on an interval
  and on forge webhooks, and dispatches a per-issue worker for each
  picked-up issue.
- **[forge](https://github.com/git-pkgs/forge)** — the library agentloop
  uses to talk to any issue tracker behind a single interface (labels,
  issues, comments, PRs). No forge-specific branches in the per-repo
  code.
- **Agent** — the AI assistant that does the actual work. Picked per
  repo and invoked through an adapter that abstracts over agent
  providers (Claude, Codex, Gemini, …) and keeps a persistent session
  per issue so a mid-run crash can resume where it left off.
  Individual issues can override the repo's agent/account by label via
  [AI tools](features.md#ai-tools) — operator-named `tools:` entries in
  the acpx-config. The agent
  reads the issue title, body and comments, but only comments authored
  by the `usernames` / `botUsernames` allowlist are forwarded — random
  commenters (and agentloop's own automated notes) are filtered out —
  so the trust boundary stays at the issue-author allowlist. The same
  allowlist (matched case-insensitively) decides which PR is an issue's
  code PR: a PR on an `issue-<N>-*` branch only counts when an
  allowlisted account opened it, so a stranger's fork PR on a matching
  branch never reaches the CI gate, review, or auto-merge. A review
  approval covers the PR and head commit it reviewed, not later pushes.
  The agent can still read other comments itself (with `gh` or a
  browser), so every prompt ends with an "Untrusted input" section: it
  names the allowlist as the only accounts that may give tasks, and
  tells the agent that text from anyone else is data. Repo files, CI
  logs and tool output stay information to act on, but cannot override
  the prompt. Repo chat also trusts the human in the chat. This is defence
  in depth against prompt injection. The real limit is what the worker's
  credentials allow, see [worker secrets](worker-secrets.md).
- **Prompt** — a record in the config DB carrying a YAML front-matter
  block and a markdown body. The front-matter declares the three labels
  (`InputLabel`, `InProcessLabel`, `OutputLabel`), concurrency, timeout,
  restart / CI-fix budgets and any routes. Prompts are edited via the
  Web UI; built-in `plan` / `code` prompts ship with the service.
- **Repo** — one repository's config + runtime state: one row-set in the
  config DB (`config.db`) plus its matching `repo-data/REPO/` runtime
  state. Each repo is ticked concurrently.

## Where configuration lives

The daemon reads all repo configuration from a single
SQLite database at `--config-db` (default
`$XDG_CONFIG_HOME/agentloop/config.db`). This is the sole source of
truth — the file-based `repo/*/config.yaml` layout was removed in
issue #839.

Provision every repo through the embedded Web UI's **Add repo** flow
(issue #700), which writes directly into the DB. The earlier
`agentloop init` / `agentloop config import` / `agentloop config
export` commands are hard-fail stubs that print a pointer to the Web
UI when run.

If the daemon finds a leftover `repo/` tree next to `--config-db` it
refuses to start with an explanatory error — delete or move the
directory aside so the stale files cannot drift from what the DB
thinks is live.

## Directory layout

```
config.db                              # config DB — the daemon's source of truth
                                       # (default: $XDG_CONFIG_HOME/agentloop/config.db)
repo-data/                             # runtime state — not tracked
  agentloop.lock                       # global lock
  REPO-NAME/
    clone-cache/                       # shared clone, seed for per-issue clones
    issues/
      NNNN/                            # per-issue clone (agent works here)
      NNNN.meta/                       # lock, counters, snapshots
        run-XXXX/                      # one directory per agent run
    chats/
      <chatId>/                        # repo-scoped chat: info + thread + messages
    chat-runs/
      <key>.meta/                      # repo-chat agent runs, keyed by synthetic
        run-XXXX/                      #   issue key so they never land in issues/
```

Repo-scoped chats (a private conversation about the repo, not tied to a forge
issue) keep their thread under `chats/<chatId>/`; the agent runs that answer
them live under `chat-runs/<key>.meta/` — a sibling of `issues/`, keyed by the
lane's synthetic issue key so the runs stay clear of the per-issue sweeps while
still matching the RunStore keyspace.

`repo-data/` defaults to
`${XDG_CACHE_HOME:-$HOME/.cache}/agentloop/<name>`; override with
`--repo-data`.
