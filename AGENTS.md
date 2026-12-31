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
- **Verify a data shape against a real instance before writing a predicate on it.** The rule above covers endpoints and headers; this one covers the *contents* of files we branch on — credentials, config, API payloads. A hand-written test fixture proves only that the code agrees with your assumption. Read the real thing first: `kubectl exec`, or the PVC on the node (`/var/lib/rancher/k3s/storage/<pv>_<ns>_<pvc>/`). #1415's refresh fix keyed on `refreshTokenExpiresAt`, a field present on a developer's own `~/.claude/.credentials.json` but **absent from the production leader's**, so every fixture passed while the shipped predicate returned false for the one credential that mattered and the fleet kept parking every ~8h (#1427, fixed in #1429). When a field's absence changes a decision, prove the field exists where it must.
- See README.md for the design (big picture, components, label state machine).
- Kubernetes is the only deployment target: agentloop ships only the k8s JobDispatcher, no local fallback.
- Merge to `main` **builds and tags; it does not deploy.** CI green on the merge sha runs `.github/workflows/version-bump.yml`, which cuts the next `v0.0.N` tag and pushes `ghcr.io/guettli/agentloop:v0.0.N` (plus `:latest`). Docs-only pushes (`*.md`/`LICENSE`) skip the rebuild — **except** `docs/**` and `KUBERNETES.md`, which are served at `/docs` from the binary (embedded via `docsite.go`) and so do rebuild.
- **Deploying is a separate, cross-repo step.** Production pins an exact tag in `guettli/gitops` (`k8s/plain/vps/agentloop/agentloop/apps_Deployment/agentloop.yaml`), so a new tag reaches nothing until that pin moves: Renovate opens the bump and auto-merges it (gitops#620, the one auto-merge exception), gitops CI then fast-forwards the `released` ref, and Flux — which tracks `released`, not `main` — applies it within ~3m. Renovate polls hourly (gitops#622), so expect up to ~1h from merge to rolled Pod.
- This used to be "merge auto-deploys", when the Deployment ran `:latest` under keel with a 1-minute poll. **keel is gone** and the image is pinned by version tag (gitops#491). Believing the old model is how the fleet silently ran five versions behind for days while a fix sat built in the registry (#1415 / gitops#483) — if a change seems not to take effect in prod, check the pinned tag in gitops before debugging the code.
- The per-repo Tracker (`internal/tracker/cached.go`) is long-lived across ticks; cache repeated forge calls (label ensures, list calls) there behind a TTL/backstop + write-through invalidation so the shared GitHub 5000/hr limit isn't re-hit every tick.
- All outbound issue/PR/comment text is redacted at the `internal/tracker.Client` write boundary (`CreateComment`, `UpdateIssueBody`, `CreateIssue`, `CreatePR`, `UpdatePRBody`) via `internal/redact.Content` — do not bypass. Add new secret sources to `redact.SecretEnvVars` so they are scrubbed automatically.
- The config DB `webhook_secret` column is a per-repo *override*; empty is normal (the daemon falls back to the daemon-wide `AGENTLOOP_WEBHOOK_SECRET`). Empty does **not** mean webhooks are off — never gate behaviour or UI on it. The authoritative wired state is `mirrorRegistry.webhookStatusFor`, which trusts an observed signature-verified delivery over the auto-install outcome (a failed install on a repo whose hook is already installed is not "no webhook" — issue #964). See KUBERNETES.md "Webhooks".

## Querying production observability (read-only)

Workers can read the production observability stack **live** when the operator
has provisioned the credentials into `agentloop-worker-env` (see
`docs/worker-secrets.md`). All access is **read-only** and reaches the `tc`
cluster over WireGuard. The env vars are **optional** — check they are set
before relying on them, and skip gracefully if the loop has not been granted
access. Metrics and logs are plain HTTP APIs reached with `curl`; the one
extra query CLI (`grpcurl`, for Parca) is baked into the worker image and
enforced by `agentloop doctor --profile worker`. **There are no traces**: span
storage was removed fleet-wide on 2026-12-10, and the ClickHouse log store
and the otelhouse gateway in front of it are gone too (logs are only in Loki).

- **Metrics — VictoriaMetrics** (`$VICTORIAMETRICS_URL`, Prometheus HTTP API,
  no auth). Query with the already-present `curl`:

  ```sh
  curl -sG "$VICTORIAMETRICS_URL/api/v1/query" \
    --data-urlencode 'query=min(node_memory_MemAvailable_bytes) by (instance)'
  ```

- **Logs — Grafana Loki** (`$LOKI_URL`, Loki HTTP API behind the
  authenticating `loki-gateway` at `http://10.0.0.10:3100`, read over
  WireGuard). `$LOKI_URL` embeds the read-only `reader` login
  (`http://reader:<password>@…`): **never print, echo or log it**, and never
  paste it (or a URL built from it) into an issue or PR. `reader` sees every
  tenant; tenants are clusters (`tc`, `p16`, `vps`). agentloop runs on `vps`;
  its lines from before 2026-12-31 are in tenant `fake`, labelled
  `tenant="agentloop"`. Multi-tenant results carry a `__tenant_id__` label
  naming the tenant. LogQL via `curl` (or `logcli`, if installed). Error
  counts per service over the last hour:

  ```sh
  curl -sG "$LOKI_URL/loki/api/v1/query_range" \
    --data-urlencode 'query=sum by (service_name) (count_over_time({tenant="vps"} | detected_level="error" [1h]))'
  ```

  Line search (`start` defaults to one hour ago; pass it to look further back):

  ```sh
  curl -sG "$LOKI_URL/loki/api/v1/query_range" \
    --data-urlencode 'query={service_name="agentloop"} |= "some text"' \
    --data-urlencode "start=$(date -d '-6 hours' +%s)" \
    --data-urlencode 'limit=100'
  ```

  Index labels: `service_name`, `k8s_namespace_name`, `k8s_pod_name`,
  `k8s_container_name`, `tenant`, `host_name` (`curl "$LOKI_URL/loki/api/v1/labels"`
  lists them). Every other OTLP attribute (`component`, `level`, `msg`, …) is
  structured metadata: filter it after the stream selector, e.g.
  `{service_name="agentloop"} | component="daemon"`.

- **CPU profiles — Parca** (`$PARCA_ADDR`, ConnectRPC/gRPC, plaintext, no auth),
  via `grpcurl`:

  ```sh
  grpcurl -plaintext "$PARCA_ADDR" list
  grpcurl -plaintext -d '{}' "$PARCA_ADDR" \
    parca.query.v1alpha1.QueryService/ProfileTypes
  ```

These are the same systems the weekly `monitoring-report` reviews, but reachable
live rather than only through a pre-generated report.

## Debugging production (the maintainer's deployment; read this before theorising)

- **Agent memory doesn't persist; put lessons in the repo.** If an error didn't tell you the cause, fix the error message first, then note the rest here or in `docs/`.
- **Start from the error string, not from guesses.** Grep the exact text in the source, follow it to the call that failed, and find which credential and component it uses. Then read the prod logs. Never explain a prod error from tokens or config on your own box (a dashboard comment on guettli/sharedinbox#1201 failed with 401; a laptop's hourly `ghs_` token was blamed, but it was the user's revoked PAT).
- **Prod is the VPS:** `ssh root@vps` (k3s). Namespace `agentloop`, deployment `agentloop`, daemon data under `/data/agentloop` inside the pod. It is managed by Flux from `guettli/gitops`, branch `released`, and secrets are SOPS-encrypted in `k8s/secrets/vps/`. Read with `kubectl`, but change things only through a gitops PR, because Flux reverts direct edits.
- **Inside an agentloop worker Pod there is no ambient cluster access** (issue #1541). Workers run with no ServiceAccount token, so a bare `kubectl` fails with "unable to load in-cluster configuration" instead of silently using the leader's token. `kubectl` works only when the loop is given a `KUBECONFIG` through `agentloop-repo-<loop>-env` / `-files` (the gitops loop has a read-only one). Without it, use the observability env vars below (Loki, VictoriaMetrics, Parca) for prod data.
- **Two kinds of forge credentials, which fail independently:**
  - The loops run with the shared bot token `GITHUB_TOKEN` (rotate it with `scripts/rotate-bot-token.sh` in gitops). Its expiry drives the shared banner.
  - Web UI actions (comment, labels, new issue, merge, close/reopen) run with the **caller's own connected PAT** (`forgeClientFor`, stored in the config DB, table `webui_object`, kind `forge`, key `<user>`). The personal banner and the `personal` part of `GET /api/v1/forge-auth` show its health.
  - Forge-request log lines carry `credential` (`tracker.WithCredential`), and action errors name the PAT ("post comment on forge as personal github.com token of guettli: …"). Keep both when adding a new forge client or action.
- **To check a user-facing banner or flow end to end, you need that user's session.** An API token (`AGENTLOOP_TOKEN` / `--token`) acts as its own user, so it never sees another user's personal-token state.

## RunStore & run directories (don't regress #1228)

- **The `run-` prefix in `NNNN.meta/` is load-bearing.** Per-run artifacts live in `NNNN.meta/run-<timestamp>/`, and the grpc RunStore parses that name back into a `runstore.RunRef` for the wire (`ParseRunDir` *requires* the `run-` prefix and a parseable timestamp), so you cannot rename a run dir out of that shape. The environment-snapshot sibling `run-sess-<session>` (`runissue.go` `sessionSnapshotKeyDir`) shares the prefix on purpose — it must stay `RunRef`-addressable too.
- **Never enumerate `run-*` with a bare `HasPrefix` + strict timestamp parse.** A non-timestamp `run-*` name (the `run-sess-*` snapshot dir) reaching such a lister throws and aborts the *whole* reconcile tick, wedging every issue in the loop (#1228 root causes B/C). Route every run-dir enumerator through `meta.runStartFromName` (or the `internal/webui` / `internal/retro` equivalents), which return `ok=false` for anything that isn't `run-<timestamp>` and skip it. Adding a new `run-`-prefixed dir that isn't a timestamped run is a trap — give it a non-`run-` name.
- **The RunStore grpc client is worker-only (`run-issue`) and must tolerate a brief RunStore restart, not fast-fail.** A daemon rollout restarts the RunStore mid-run; the client rides it out with `WaitForReady` + fast reconnect backoff and buffer-and-replay `output`/`stderr` streams (#1237), bounded by the worker Job's `activeDeadlineSeconds`. Don't reintroduce fast-fail-on-`Unavailable`; keep unary calls bounded (`unaryCallTimeout`) so a hard-down RunStore still exits preflight promptly. The reconnect logs (`runstore stream reconnected`, #1256) are the only prod signal it fired — keep them.
- **The daemon drains in-flight workers on shutdown** (`RUNSTORE_DRAIN_TIMEOUT`, #1257): the RunStore goroutine must keep serving until the process exits. If you touch daemon shutdown ordering, keep it alive through the drain, and keep `terminationGracePeriodSeconds > RUNSTORE_DRAIN_TIMEOUT` in the manifest. See KUBERNETES.md "Rolling the daemon without losing in-flight runs".

## Local environment & reproducing CI before pushing

- **Bootstrap once per box/clone, before your first commit or lint: `./scripts/ensure-env.sh`** (idempotent, non-fatal). It installs the CI toolchain via `mise` (`go` pinned to go.mod, `gh`, `task`, `golangci-lint` pinned to `.dagger/main.go`, `prek`, `shellcheck`, `node`, `pnpm`) plus `deadcode` (`go install`) and activates the `prek` commit hook. `gh` reads `GH_TOKEN` from the env — prefer it over hand-rolled curl for PR/issue/CI ops. The worker Pod runs it automatically from `run-issue`'s preflight; the Go-less worker image skips the Go tools (they run in CI). See issue #1216.
- **Reproduce the CI gate before every push** — CI (`task check`, via Dagger) fails on things `go vet`/`gofmt`/`go test` do NOT catch, so run locally first:
  - `gofmt -l .` (must be empty), `go vet ./...`
  - `task lint` (golangci-lint — catches `unconvert`, `errcheck`, `errorlint`, …). If it (or the prek hook) fails with "no such file or directory" for files under a *different* clone's path, its cache is stale from a deleted clone: `golangci-lint cache clean`, or point `GOLANGCI_LINT_CACHE` at a fresh dir.
  - `task deadcode` (`scripts/deadcode.sh`) — **fails on any exported func unreachable from `main()`**; test-only helpers must live in `_test.go`, and anything `main()` can't reach must be deleted or wired up.
  - `task generate-check` if you touched API/openapi or other generated sources.
  - or just `task check` for the lot.
- **Dagger CLI/engine mismatch hides as a module error.** Only possible against a shared engine (`DAGGER_ENGINE`); a self-provisioned engine always matches `DAGGER_VERSION` (`.github/workflows/dagger.yml`). The handshake succeeds and the run dies later, e.g. `Cannot query field "asCollection" on type "TypeDef"` (#1518). Check `client-version`/`server-version` on the `connected` line first; fix by moving the engine, not the pin. See [docs/dagger.md](docs/dagger.md#cli--engine-version-lock-step).

## Architecture quick-map (skip the re-discovery)

- **k8s is hand-rolled JSON** (`internal/k8s`): a REST `Client` over `map[string]any` `PodSpec`/`Job` structs, NOT `k8s.io/api` (an `imports_guard_test.go` enforces this). Jobs are created via `CreateJob`; labels use the `agentloop.io/*` namespace.
- **Loop config lives in the config DB** (`internal/configdb`, SQLite): one `config.Config` row per loop + side tables, whole-repo `UpsertRepo` full-replace, numbered `schema_vN.sql` migrations (auto-discovered from the embed). Add a field: new `schema_vN.sql` + wire `crud.go` INSERT/`loadRepoRow` + extend `fullyPopulatedRepo()` (round-trip test) + drop the addition in the migration-rewind test.
- **Mutable per-loop/per-trigger state is files, not the DB**: `internal/meta` (per-issue key/value under `NNNN.meta/`) or a JSON file at the loop root (e.g. `cooldown.json`, `repo-triggers.json`).
- **Issue-body managed sections**: `<!-- agentloop:<name> -->…<!-- /agentloop:<name> -->`, helpers in `internal/loop/plan.go` (`appendManagedSection`, `extractManagedSection`, …).
- **Author trust**: only issues from `Config.Usernames`/`BotUsernames` are acted on (`Runner.authorAllowed`). The same allowlist gates which PR is an issue's PR: every branch-prefix lookup passes `Runner.acceptPR` (`tracker.PRAcceptFunc`) and open-PR sweeps go through `Runner.allowedOpenPRs` — a new branch→issue lookup must do the same (#1596).
- **The clone shells out to `git`** (`internal/clone`; no go-git) — `ResolveRef`, `ListTree`, `DiffFiles`.
- **Injectable hooks on `loop.Runner`** (exported func fields like `SyncBranch`, `DispatchRepoJob`) are set by the scheduler and stubbed in tests — follow that pattern for new tick work.
