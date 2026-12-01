# Worker secrets

AgentLoop hands each worker (and the agent inside it) a set of **convention-named
Secrets** — some delivered as env vars, some mounted as files. The operator
creates the Secrets out-of-band (`kubectl`/GitOps); AgentLoop only references
them **by name**, so no secret value ever passes through the config DB or the
leader process. Every reference is **optional**, so an absent Secret at any level
is a plain no-op.

## Two families, one delivery path each

Each Secret has **exactly one** delivery path, picked by its name suffix. A
Secret can never leak the wrong way: an env Secret is never mounted, a file
Secret is never put in the environment.

| Delivery | Secret names (instance / repo / issue) |
|---|---|
| **env vars** (`envFrom`) | `agentloop-worker-env` · `agentloop-repo-<loop>-env` · `agentloop-repo-<loop>-issue-<n>-env` |
| **files** (read-only volume) | `agentloop-worker-files` · `agentloop-repo-<loop>-files` · `agentloop-repo-<loop>-issue-<n>-files` |

`<loop>` is the loop name run through dns1123. The repo/issue levels are only
added when the loop name is non-empty.

### The three levels

Both families share the same instance → repo → issue levels, injected in order,
most-specific last:

| Level | Scope |
|---|---|
| `agentloop-worker-<suffix>` | instance-wide (every worker) |
| `agentloop-repo-<loop>-<suffix>` | one repo (loop) |
| `agentloop-repo-<loop>-issue-<n>-<suffix>` | one issue |

### `-env` — env vars, via `envFrom`

Every data key of an `-env` Secret becomes an environment variable on the worker
verbatim, which the agent inherits. On a duplicate key the more-specific level
wins (issue > repo > instance), and container env still wins over all of them.

Use for tokens, API keys, base URLs, paths.

### `-files` — files, via a read-only volume mount

Every data key of a `-files` Secret becomes a file, read-only, under:

```
/run/agentloop/secrets/instance/<key>
/run/agentloop/secrets/repo/<key>
/run/agentloop/secrets/issue/<key>
```

Use for **file-shaped** credentials that a tool wants as a path, not an env var:
a kubeconfig, a TLS client cert, an SSH key, an `.npmrc`.

Each level is a separate subdirectory (not one merged directory), so two levels
may reuse the same key without colliding, and precedence stays explicit.

A `-files` Secret **never** enters the environment. That is the whole point of
the split: a file-shaped value (a raw kubeconfig) placed in an `-env` Secret
would also surface as an environment variable — one the fixed
`redact.SecretEnvVars` allowlist does not scrub — so a credential would land in
the environment and in agent output. Keeping file-shaped values in the `-files`
family removes that gap entirely (issue #1185).

> **Not available in devcontainer mode.** Workers built by envbuilder rebuild
> `/` and temp-remount every existing mount, which fails on read-only Secret
> volumes (`temp remount: … permission denied`). So the `-files` mounts are
> skipped for devcontainer repos; their `-env` Secrets still arrive as env vars.
> File-shaped secrets in devcontainer mode need envbuilder ignore-path support.
>
> **The same applies to read-only mounts the job template declares.** #1187
> covered only the mounts the dispatcher *injects*; a read-only `volumeMount` on
> `containers[0]` in the shared job template reached envbuilder untouched and
> crash-looped the Pod the same way. Those are now dropped too, and each one is
> logged at WARN naming the mount and why (issue #1405). A mount counts as
> read-only when it says so **or** when its volume type forces it — `image`,
> `secret`, `configMap`, `projected`, `downwardAPI` are mounted read-only by the
> kubelet whatever `readOnly` says.
>
> Only `containers[0]` is filtered: init containers are not replaced by
> envbuilder, so theirs are kept (`install-kubectl` needs its read-only
> `/toolchain` mount to deliver kubectl). The consequence for a devcontainer
> repo is that anything the shared template mounts is simply not there — the
> repo's own devcontainer must provide it. That is the intended split
> (see [dev-environment.md](dev-environment.md)), but it is why the WARN names
> each dropped mount: otherwise it surfaces later as a mysteriously missing tool.

## Forge token: per-run GitHub App tokens (in progress, #1623)

Today every worker gets the same forge token (`GITHUB_TOKEN` from the
`agentloop-github-token` Secret). If an agent is tricked by text it reads,
that token is the blast radius: every repo the bot account can push to.

The replacement is a GitHub App. The leader mints an installation token
for **one** repo, the one the run belongs to, with only these permissions:
`contents`, `pull_requests` and `issues` write; `checks`, `actions` and
`metadata` read. There are no `workflows` or `packages` permissions, so
an agent cannot change CI or push images. Tokens live one hour.

Configure the App for the leader with:

| Env | Meaning |
|---|---|
| `AGENTLOOP_GITHUB_APP_ID` | the App ID |
| `AGENTLOOP_GITHUB_APP_KEY_FILE` | path to the App's PEM private key, mounted from a Secret |

Check the setup without starting anything. The command prints what the
token grants, never the token:

```sh
agentloop github-app check --repo guettli/agentloop
```

The App must be installed on every repo it should serve.
`github-app check` reports "not installed" otherwise.

With both env vars set, the leader serves the RunStore RPC
`GetForgeToken`. The request names no repo: the leader takes the loop from
the calling worker Pod's authenticated identity, so a worker can only ever
get a token for its own repo. At dispatch the leader also records the repo
on the Pod (annotation `agentloop.io/repo-url`). It mints only while that
still is the loop's configured repo, so editing or re-creating a loop never
gives a running Pod another repo's token. Setting only one of the two env
vars is an error at start-up.

With the App configured, every worker gets
`AGENTLOOP_FORGE_TOKEN_FROM_LEADER=1` and works like this:

- **git:** `agentloop git-credential` asks the leader for a fresh token
  on every push or fetch, for `github.com` only.
- **gh:** `run-issue` puts a `gh` wrapper first on `PATH`. Each call runs
  `agentloop forge-token` and passes the result to the real `gh` as
  `GH_TOKEN`.
- **Start-up check:** `run-issue` fetches one token at preflight. A
  broken setup fails the run there, not at the first push. It then
  removes `GITHUB_TOKEN` and `GH_TOKEN` from the agent's environment.
- **Devcontainer mode:** the `clone-repo` init container gets the
  RunStore token mount and env, so it fetches its token the same way. The
  `runstore-token` init container now runs first.

- **The `clone-repo` and `doctor` init containers** (and no others) get
  the same RunStore token mount and env, so their credential check uses
  the leader too. The `runstore-token` init container runs first.
- **ensure-env.sh** gets one token, as `GITHUB_TOKEN` and
  `MISE_GITHUB_TOKEN`, in its own environment only, so its GitHub calls
  are not rate limited as anonymous.
- **Only github.com loops** use this. Loops on other forges keep their
  own token.
- **No leftovers allowed.** If any forge token variable is still set in a
  worker, the run fails at preflight. Unsetting it would not hide it from
  the agent.

**Operator steps to switch a cluster:**

1. Install the App on every GitHub repo AgentLoop manages. A loop without
   it fails at preflight, and `agentloop github-app check` shows it.
2. Mount the App key into the leader and set both env vars.
3. Remove `GITHUB_TOKEN` from the worker Job template (`worker` and
   `doctor` containers) and from every `agentloop-*-env` Secret.

**Limits:**
- The token covers only the loop's own repo. An agent can no longer
  read other private repos, such as private Go modules or submodules.
- A devcontainer's own setup (envbuilder, `postCreateCommand`) runs
  before `run-issue` and gets no token.

Agent commits and PRs are then authored by the App's bot account, so
add it to the loop's `botUsernames`. Agents can no longer push changes
under `.github/workflows/`; that needs a human.

## Migration / breaking change

The old `agentloop-*-secrets` name is **retired**. It injected the same Secret
both as env vars *and* as files, which is exactly the leak above. It is no longer
consumed at all, and a dispatch now **fails with a clear error** if such a Secret
still exists — telling the operator to rename it:

- keys the worker reads as **env vars** → move to the matching `-env` Secret;
- keys the worker reads as **files** → move to the matching `-files` Secret.

For example, split `agentloop-repo-acme-secrets` into
`agentloop-repo-acme-env` (its token/URL keys) and `agentloop-repo-acme-files`
(its kubeconfig/cert keys). This is a breaking change; the leader's existence
check is metadata-only, so no secret value is read to detect the old name.

## Example: a read-only kubeconfig, per repo

A tenant who owns a cluster grants a coding agent read-only access **without
handing AgentLoop any cluster access** — the credential is just data in their
own repo Secret. The kubeconfig is file-shaped, so it goes in the `-files`
family and never touches the environment.

1. Against **their** cluster (where they have admin, the operator does not):

   ```sh
   go run github.com/syself/readonly-kubernetes-service-account@latest \
     kubeconfig --apply --long-lived -o kubeconfig agent-readonly
   ```

2. Store it under key `config` in their repo **files** Secret:

   ```sh
   kubectl -n agentloop create secret generic agentloop-repo-<repo>-files \
     --from-file=config=./kubeconfig
   ```

3. Their workers mount it at `/run/agentloop/secrets/repo/config`. Point the
   agent at it with `KUBECONFIG` on the repo **env** Secret — the path is not
   itself a secret, so it belongs in `-env`:

   ```sh
   kubectl -n agentloop create secret generic agentloop-repo-<repo>-env \
     --from-literal=KUBECONFIG=/run/agentloop/secrets/repo/config
   ```

The agent can now `kubectl get ...` against that cluster, scoped to that repo's
workers only. See the gitops `docs/cluster-access.md` use case, and the
read-only role notes in the syself tool for what `read-all-except-secrets`
allows (everything read except Secrets and exec/attach/port-forward/proxy).

## Example: read-only access to the production observability stack

Grant agents live **read** access to the same VictoriaMetrics / otelhouse
ClickHouse / Parca stack the weekly `monitoring-report` reviews, so they can
query metrics, logs, traces and CPU profiles directly instead of only reading a
pre-generated report (issue #1132). The query CLIs — `clickhouse-client` and
`grpcurl` — are baked into the worker image; only the endpoints and read
credentials are injected here. `curl` (for VictoriaMetrics' Prometheus HTTP
API) is already present.

These are all env vars, so put the endpoints and credentials on the **instance
env** Secret so every worker gets them (all access is read-only):

```sh
kubectl -n agentloop create secret generic agentloop-worker-env \
  --from-literal=VICTORIAMETRICS_URL=http://victoriametrics.monitoring.internal:8428 \
  --from-literal=PARCA_ADDR=parca.monitoring.internal:7070 \
  --from-literal=OTEL_CLICKHOUSE_HOST=clickhouse.monitoring.internal \
  --from-literal=OTEL_CLICKHOUSE_PORT=9000 \
  --from-literal=OTEL_CLICKHOUSE_USER=otel_ro \
  --from-literal=OTEL_CLICKHOUSE_PASSWORD=... \
  --from-literal=OTEL_CLICKHOUSE_DATABASE=otel
```

| Key | System | Notes |
|---|---|---|
| `VICTORIAMETRICS_URL` | metrics | Prometheus HTTP API, no auth. Reuses the name the daemon reads. |
| `PARCA_ADDR` | CPU profiles | Parca ConnectRPC address (`host:port`), plaintext, no auth. |
| `OTEL_CLICKHOUSE_HOST` / `_PORT` | logs + traces | ClickHouse native protocol (port 9000). |
| `OTEL_CLICKHOUSE_USER` / `_PASSWORD` | logs + traces | A read-only user, **distinct** from the daemon's `CLICKHOUSE_DSN`. `_PASSWORD` is scrubbed from agent output by `internal/redact`. |
| `OTEL_CLICKHOUSE_DATABASE` | logs + traces | Usually `otel` (the `otel_logs` / `otel_traces` tables). |

The hostnames above are placeholders;
substitute your own. AGENTS.md documents the query recipes agents use against
these vars. Provision a **read-only** ClickHouse user — agents must never be
handed a write- or admin-capable credential.
