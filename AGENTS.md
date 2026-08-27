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
- Merge to `main` auto-deploys: builds `:latest` and rolls the Pod. Docs-only pushes (`*.md`/`LICENSE`) skip the rebuild and don't roll — **except** `docs/**` and `KUBERNETES.md`, which are served at `/docs` from the binary (embedded via `docsite.go`) and so do roll. See `.github/workflows/version-bump.yml`.
- The per-repo Tracker (`internal/tracker/cached.go`) is long-lived across ticks; cache repeated forge calls (label ensures, list calls) there behind a TTL/backstop + write-through invalidation so the shared GitHub 5000/hr limit isn't re-hit every tick.
- All outbound issue/PR/comment text is redacted at the `internal/tracker.Client` write boundary (`CreateComment`, `UpdateIssueBody`, `CreateIssue`, `CreatePR`, `UpdatePRBody`) via `internal/redact.Content` — do not bypass. Add new secret sources to `redact.SecretEnvVars` so they are scrubbed automatically.
- The config DB `webhook_secret` column is a per-repo *override*; empty is normal (the daemon falls back to the daemon-wide `AGENTLOOP_WEBHOOK_SECRET`). Empty does **not** mean webhooks are off — never gate behaviour or UI on it. The authoritative wired state is `mirrorRegistry.webhookStatusFor`, which trusts an observed signature-verified delivery over the auto-install outcome (a failed install on a repo whose hook is already installed is not "no webhook" — issue #964). See KUBERNETES.md "Webhooks".

## Local environment & reproducing CI before pushing

- **Bootstrap once per box/clone: `./scripts/ensure-env.sh`** (idempotent, non-fatal). It installs the CI toolchain via `mise` (`go` pinned to go.mod, `gh`, `task`, `golangci-lint` pinned to `.dagger/main.go`, `prek`, `shellcheck`) plus `deadcode` (`go install`) and activates the `prek` commit hook. `gh` reads `GH_TOKEN` from the env — prefer it over hand-rolled curl for PR/issue/CI ops. The worker Pod runs it automatically from `run-issue`'s preflight; the Go-less worker image skips the Go tools (they run in CI). See issue #1216.
- **Reproduce the CI gate before every push** — CI (`task check`, via Dagger) fails on things `go vet`/`gofmt`/`go test` do NOT catch, so run locally first:
  - `gofmt -l .` (must be empty), `go vet ./...`
  - `task lint` (golangci-lint — catches `unconvert`, `errcheck`, `errorlint`, …)
  - `task deadcode` (`scripts/deadcode.sh`) — **fails on any exported func unreachable from `main()`**; test-only helpers must live in `_test.go`, and anything `main()` can't reach must be deleted or wired up.
  - `task generate-check` if you touched API/openapi or other generated sources.
  - or just `task check` for the lot.

## Architecture quick-map (skip the re-discovery)

- **k8s is hand-rolled JSON** (`internal/k8s`): a REST `Client` over `map[string]any` `PodSpec`/`Job` structs, NOT `k8s.io/api` (an `imports_guard_test.go` enforces this). Jobs are created via `CreateJob`; labels use the `agentloop.io/*` namespace.
- **Loop config lives in the config DB** (`internal/configdb`, SQLite): one `config.Config` row per loop + side tables, whole-repo `UpsertRepo` full-replace, numbered `schema_vN.sql` migrations (auto-discovered from the embed). Add a field: new `schema_vN.sql` + wire `crud.go` INSERT/`loadRepoRow` + extend `fullyPopulatedRepo()` (round-trip test) + drop the addition in the migration-rewind test.
- **Mutable per-loop/per-trigger state is files, not the DB**: `internal/meta` (per-issue key/value under `NNNN.meta/`) or a JSON file at the loop root (e.g. `cooldown.json`, `repo-triggers.json`).
- **Issue-body managed sections**: `<!-- agentloop:<name> -->…<!-- /agentloop:<name> -->`, helpers in `internal/loop/plan.go` (`appendManagedSection`, `extractManagedSection`, …).
- **Author trust**: only issues from `Config.Usernames`/`BotUsernames` are acted on (`Runner.authorAllowed`).
- **The clone shells out to `git`** (`internal/clone`; no go-git) — `ResolveRef`, `ListTree`, `DiffFiles`.
- **Injectable hooks on `loop.Runner`** (exported func fields like `SyncBranch`, `DispatchRepoJob`) are set by the scheduler and stubbed in tests — follow that pattern for new tick work.
