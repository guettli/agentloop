# Project Guidelines for AI Agents

- Fail instead of guessing: For example use strict yaml parsing, fail on unknown fields.
- I prefer explicit code. Avoid fallbacks. Fail if something is missing
- Use Taskfile
- Avoid "else", use "return/continue early"
- Use package manager of the correspoding language: go.mod, pnpm, ...
- Commit style: many small commits, one per feature.
- State must survive a fresh worker Pod on every tick — persist it under `repo-data/REPO/issues/NNNN.meta/`, never only in memory.
- Issue-tracker access goes through forge (`github.com/git-pkgs/forge`); agents are run via `acpx`.
- For manual end-to-end testing use this repo itself (guettli/agentloop).
- Verify an external integration (a provider base URL, an API dialect, an auth header) against the live API *before* documenting it — do not write the recipe from memory. E.g. OpenRouter serves the Anthropic Messages API at `/api/v1/messages`, so `ANTHROPIC_BASE_URL` is `https://openrouter.ai/api` (the client appends `/v1/messages`), while `OPENAI_BASE_URL` is `https://openrouter.ai/api/v1`; a guessed `/api/v1` for the Anthropic path 404s (fixed in #1103).
- See README.md for the design (big picture, components, label state machine).
- Kubernetes is the only deployment target: agentloop ships only the k8s JobDispatcher, no local fallback.
- Merge to `main` auto-deploys: builds `:latest` and `keel` rolls the Pod. Docs-only pushes (`*.md`/`LICENSE`) skip the rebuild and don't roll — **except** `docs/**` and `KUBERNETES.md`, which are served at `/docs` from the binary (embedded via `docsite.go`) and so do roll. See `.github/workflows/version-bump.yml`.
- The per-repo Tracker (`internal/tracker/cached.go`) is long-lived across ticks; cache repeated forge calls (label ensures, list calls) there behind a TTL/backstop + write-through invalidation so the shared GitHub 5000/hr limit isn't re-hit every tick.
- All outbound issue/PR/comment text is redacted at the `internal/tracker.Client` write boundary (`CreateComment`, `UpdateIssueBody`, `CreateIssue`, `CreatePR`, `UpdatePRBody`) via `internal/redact.Content` — do not bypass. Add new secret sources to `redact.SecretEnvVars` so they are scrubbed automatically.
- The config DB `webhook_secret` column is a per-repo *override*; empty is normal (the daemon falls back to the daemon-wide `AGENTLOOP_WEBHOOK_SECRET`). Empty does **not** mean webhooks are off — never gate behaviour or UI on it. The authoritative wired state is `mirrorRegistry.webhookStatusFor`, which trusts an observed signature-verified delivery over the auto-install outcome (a failed install on a repo whose hook is already installed is not "no webhook" — issue #964). See KUBERNETES.md "Webhooks".
