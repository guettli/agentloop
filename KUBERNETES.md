# Running agentloop in Kubernetes

agentloop is a Kubernetes-only Go binary: the long-running entrypoint
(`agentloop daemon`) refuses to start outside a Pod.
Any Kubernetes distribution can host it: this guide uses
[k3s](https://k3s.io/) as the example because it installs with one command on
a single VM, but the same manifests work on GKE, AKS, EKS, Syself, OpenShift,
k0s, kind/minikube — anything that speaks the Kubernetes API.

## The deployment model

agentloop runs as a long-lived `Deployment` — a single `agentloop daemon` Pod —
and every per-issue agent run is dispatched as its own short-lived
`batch/v1.Job` ("worker Pod"). There is no in-process agent mode.

The `daemon` Pod dispatches worker Jobs, hosts the RunStore gRPC server the
PV-free workers dial, and serves the read-only Web UI and the forge webhook
receiver (so a labelled issue picks up an agent within seconds). It owns a
single `ReadWriteOnce` PVC, so run it at **`replicas: 1`** with
`strategy: Recreate` — do not scale it beyond one replica.

A `CronJob` is the wrong shape for either: the process needs to stay up between
ticks (it owns the Lease, serves webhooks, and holds the in-memory tick
channel).

Because agents run in separate worker Pods, the deployment needs three things a
bare process did not:

- **RBAC** — a `ServiceAccount` + `Role` + `RoleBinding` granting
  `create/list/watch/delete` on `batch/jobs`, `get/list/watch` on `pods`,
  `pods/log` and `configmaps`.
- **A worker PodSpec `ConfigMap`** (`agentloop-job-template` by default) — the
  template every worker Job is built from. The dispatcher overlays
  `container[0].command` with `agentloop run-issue …` and a few
  `AGENTLOOP_ISSUE_*` env vars; everything else (image, securityContext,
  envFrom, volumes, resources) is passed through verbatim.
- **A leader-only `repo-data` PVC** — `ReadWriteOnce` is enough because only the
  daemon Pod mounts it (the default `local-path` StorageClass on k3s works
  as-is). Workers are PV-free: they exchange run files with the leader over the
  RunStore gRPC service (see "Worker Jobs"), so no volume is shared across Pods.

## What you need

| Object | Purpose |
|---|---|
| Container image | Holds the `agentloop` binary, `acpx` (from `pnpm-lock.yaml`) and any agent CLI it launches. |
| `ServiceAccount` + `Role` + `RoleBinding` | Let the process create worker Jobs, read their Pods/logs, and read the job-template ConfigMap. |
| `agentloop-job-template` `ConfigMap` | The worker PodSpec every per-issue Job is built from. |
| `repo-data` `PersistentVolumeClaim` | The daemon's only durable store (`ReadWriteOnce`, mounted by the leader Pod alone): per-issue meta, locks, rate-limit state, the config DB and the run output workers stream in over the RunStore. |
| `agentloop-runstore` `Service` | The `:8090` gRPC endpoint PV-free workers dial to reach the leader's RunStore. |
| `Secret` | Holds `GITHUB_TOKEN` (or the equivalent forge token). The agent CLI's own credentials live on the leader's PVC, **not** here — see "Agent authentication" below. |
| The config DB (`/data/config.db`) | The SQLite store on the same PVC that holds every repo's config, prompts and `acpx-config`. Populate it through the Web UI's **Add repo** flow; the file-based `repo/*/config.yaml` layout was removed in issue #839. See "Delivering the repo config" below. |
| `Deployment` | `agentloop daemon`, a single Pod (`replicas: 1`, `strategy: Recreate`). |

## Building the image

The repo ships a Dockerfile at [`docker/Dockerfile`](docker/Dockerfile), and
CI publishes an **amd64-only** image to `ghcr.io/guettli/agentloop` on every
version bump, tagged both `:vMAJOR.MINOR.PATCH` and `:latest`. amd64-only
roughly halves the publish wall-clock and therefore the time until
the Deployment rolls (see "Auto-deploy with keel" below). If you need arm64, build
your own image from `docker/Dockerfile`. Use the published image directly (as
the manifests below do), or build your own:

```bash
docker build -f docker/Dockerfile -t agentloop:dev .
```

`tini` is the image's PID 1 (signal forwarding and zombie reaping) — handy for
both the leader Pod and the per-issue worker Pods.

The agent CLI itself (Claude, Codex, Gemini, …) is launched by `acpx`; install
whichever one your `acpx-config` selects in the same image. The agent CLI
signs in with its own credentials, stored under `$HOME` on the PVC — see
"Agent authentication" below for where they live, how to inspect the active
account, and how to re-authenticate.

## The manifest

A ready-to-apply, end-to-end manifest lives at
[`contrib/k8s/agentloop.yaml`](contrib/k8s/agentloop.yaml). It is the single
source of truth for a working deployment and bundles everything from "What you
need": the `Namespace`, `ServiceAccount`, `Role`/`RoleBinding`, `Secret`, the
leader-only `repo-data` PVC, the `agentloop-runstore` `Service`, the
`agentloop-job-template` worker PodSpec `ConfigMap` and the `Deployment`.

As shipped it runs `agentloop daemon` as a single Pod (worker Pods run PV-free,
dialing the leader's RunStore) and reads its repo set from
`--config-db=/data/config.db` (the SQLite file on the `repo-data` PVC). To use
it, adjust:

- the image reference (if you build your own),
- the `storageClassName` on the PVC (any `ReadWriteOnce` class; blank uses the
  cluster default, e.g. `local-path` on k3s),
- the tokens in the `Secret`: the forge token, plus the optional per-tenant
  `OTLP_JWT` and `CLICKHOUSE_DSN` (see "Observability" below). Keep the
  `OTLP_JWT` key even without a telemetry gateway, because the worker
  PodSpec references it; a placeholder value is fine.
- add repos through the Web UI — see "Delivering the repo config" below.

Then `kubectl apply -f contrib/k8s/agentloop.yaml`.

### Observability

Both the daemon Pod and every worker Job Pod push traces, metrics **and**
logs over OTLP straight to the multi-tenant otelhouse gateway
(`otelhouse-gateway.otelhouse.svc:4318`). There is no collector in the agentloop
namespace and nothing scrapes the Pods; the manifest sets
`OTEL_EXPORTER_OTLP_ENDPOINT` / `_PROTOCOL` / `_HEADERS` (a Bearer `OTLP_JWT`)
and `OTEL_RESOURCE_ATTRIBUTES=tenant=agentloop` on both. The worker Pod gets the
same env so the `TRACEPARENT` the dispatcher injects actually produces **one**
trace across the Pod boundary rather than two unrelated ones.

Read-back (the `/ci/<traceID>` viewer and `/explore`) goes
through `CLICKHOUSE_DSN`, pointing at otelhouse's shared ClickHouse as the
read-only `agentloop_ro` user. There is no private database: which rows that
user sees is decided in ClickHouse. Row policies on the tenant resource
attribute can scope it to its tenant; without them, the CI viewer and
`/explore` show every tenant's rows to anyone logged into the Web UI. The full picture is in
[docs/otel.md](docs/otel.md).

### The daemon's HTTP surface and probes

The shipped `Deployment` runs `agentloop daemon` as a single Pod: it dispatches
worker Jobs, hosts the RunStore gRPC server the PV-free workers dial, and serves
the Web UI, the CI trace viewer and the forge webhook receiver on `:8080` — on
top of the RBAC, the `agentloop-job-template` ConfigMap, the `repo-data` PVC and
the `agentloop-runstore` Service. Two things it needs:

- `CLICKHOUSE_DSN` in the `Secret` must be real: `daemon` **requires** it and
  exits non-zero at startup when it is empty or cannot be opened (issue #646
  removed the fallback).
- `AGENTLOOP_PG_DSN` (optional) turns on the run database (agentloop#1516 C2):
  a Postgres that keeps a durable copy of every run's RunStore files (prompt,
  acpx-config, output.json, stderr, session snapshot). The files on the volume
  stay the working copy every reader uses; at startup the daemon restores the
  ones missing from the volume, so a new Pod on an empty volume continues with
  them, and once copies the files that predate the database into it. A
  configured but unreachable database is a startup failure only on a fresh
  volume (no run trees yet), where the restore is the point; on a volume in use
  the daemon starts without the copy, logs that at error level, and the next
  start with the database copies what it wrote meanwhile. The reference
  deployment points it at a CloudNativePG cluster that archives its WAL to S3
  (the `uri` key of the operator's `<cluster>-app` Secret).
- The HTTP port is wired to liveness/readiness probes:

  ```yaml
  ports:
    - name: http
      containerPort: 8080
  livenessProbe:
    httpGet: { path: /livez, port: http }
    periodSeconds: 10
    failureThreshold: 3
  readinessProbe:
    httpGet: { path: /readyz, port: http }
    periodSeconds: 10
    failureThreshold: 3
  ```

`/livez` (aliased as `/healthz`) deliberately checks **nothing external**: if it
pinged ClickHouse or the config DB, someone else's outage would restart the
daemon and destroy the in-flight tick plus the adopted worker Jobs. `/readyz`
checks the config DB and the passkey store — but not ClickHouse, whose loss
degrades only the trace viewer.

### Delivering the repo config

The daemon reads its repo set from a SQLite config DB at
`--config-db=/data/config.db` (on the same `repo-data` PVC). It is the
sole source of truth: the file-based `repo/*/config.yaml` layout, its
`agentloop init` / `agentloop config import` / `agentloop config export`
CLI companions and the earlier `git-sync` sidecar were all removed in
issue #839.

Provision every repo through the Web UI's `/repos` page (or the
`/api/v1/repos` endpoints); a fresh DB starts empty, and each **Add
repo** submission writes rows in place. To back the DB up, snapshot
the SQLite file directly (for example with `sqlite3
/data/config.db .dump > backup.sql` inside the leader Pod), or attach
a scheduled backup Job to the same PVC.

### `HOME` and persistence

The shipped manifest mounts the leader's `$HOME` from the `repo-data` PVC (a
`subPath`), so both the acpx session store (`~/.acpx/sessions/`, the per-issue
conversation record that lets a crashed run resume without losing context) and
the agent CLI's login (`~/.claude/`, or the equivalent for other agents) survive
Pod restarts and rollouts. PV-free worker Pods keep `$HOME` on a per-Pod
`emptyDir` and seed it from the leader over the RunStore. See "Agent
authentication" below for the full model.

## Quickstart on k3s

k3s is a one-command single-node cluster, handy for evaluation. Its default
`local-path` StorageClass is `ReadWriteOnce`, which is fine here because every
Pod lands on the one node.

```bash
# 1. Install k3s on a Linux VM. Its kubeconfig is written to
#    /etc/rancher/k3s/k3s.yaml, root-owned and mode 600 — leave it that way.
curl -sfL https://get.k3s.io | sh -

# 2. From your workstation, copy the kubeconfig over with scp (don't widen its
#    permissions on the VM), then repoint it at the VM's address.
scp root@<vm>:/etc/rancher/k3s/k3s.yaml ~/.kube/agentloop.yaml
chmod 600 ~/.kube/agentloop.yaml
sed -i 's#https://127.0.0.1:6443#https://<vm>:6443#' ~/.kube/agentloop.yaml
export KUBECONFIG=~/.kube/agentloop.yaml

# 3. Edit contrib/k8s/agentloop.yaml: set the Secret tokens. The shipped
#    manifest already targets a single node — agentloop daemon, replicas: 1,
#    a ReadWriteOnce local-path PVC — so nothing else needs changing. k3s
#    pulls ghcr.io/guettli/agentloop:latest from the registry automatically.
kubectl apply -f contrib/k8s/agentloop.yaml

# 3a. Open the Web UI and add a repo (see "Delivering the repo config").
#     The daemon starts with an empty config DB and ticks nothing until
#     the first repo lands.

# 4. Watch the tick log.
kubectl -n agentloop logs -f deploy/agentloop
```

To run a locally built image instead of the published one, import it into
k3s's containerd and set the Deployment's `image:` to match:

```bash
docker build -f docker/Dockerfile -t agentloop:dev .
docker save agentloop:dev | sudo k3s ctr images import -
```

You should see one `tick` log record per cycle in the leader Pod's logs. Inside
a Pod the logger emits JSON (`AGENTLOOP_LOG_FORMAT=text` overrides it), so the
line looks like this — one attribute per tick summary key, secrets already
redacted by the handler, and `trace_id`/`span_id` linking it to the tick's span
in the `/ci/<traceID>` viewer:

```json
{"time":"2026-07-11T09:15:04.812Z","level":"INFO","msg":"tick","loop":"agentloop",
 "trace_id":"4b1f…","span_id":"a91c…","runs":1,"input":2,"errors":0,"merged":1,
 "waiting":0,"skipped":3,"…":0}
```

Pipe it through `jq` for readability (`kubectl -n agentloop logs -f
deploy/agentloop | jq -r 'select(.msg=="tick")'`). The same counters are exposed
on `/metrics` as `agentloop_tick_*_total{loop}` and pushed over OTLP — see
"Observability".

## Worker Jobs

Every per-issue agent run is a `batch/v1.Job` ("worker Pod"). The leader
dispatches the Job; the PV-free worker clones the repo itself, streams its
inputs (prompt, acpx-config) from the leader's RunStore and writes
`run-XXXX/output.json` back over it, and the leader's next tick reads the
result. The Job is built from the `agentloop-job-template` ConfigMap: the
dispatcher overlays `container[0].command` with `agentloop run-issue …` and
injects the `AGENTLOOP_ISSUE_*` and `RUNSTORE_*` env vars plus the clone
flags, while everything else (image, securityContext, envFrom, volumes,
imagePullSecrets, resource requests) is passed through verbatim.

### RunStore authentication

Every RunStore RPC carries a bearer token, and the server accepts one kind:
a **Pod-bound ServiceAccount token** with audience `agentloop-runstore`
(issue #1540). The shared `RUNSTORE_TOKEN` it used to accept is gone; a
daemon that still has it set logs a warning at startup and ignores it.

- Every PV-free worker gets one: the Job requests it as a projected volume for
  the Job's whole lifetime, an init container (`runstore-token`) copies it to
  `/run/agentloop/runstore/token` in a small in-memory `emptyDir`, and the
  worker reads it from `RUNSTORE_TOKEN_FILE` on every call. The copy is needed
  because envbuilder fails on read-only mounts, and projected volumes are
  always read-only. The Job spec itself holds no secret. The leader checks it with a `TokenReview`, looks up the Pod it is bound to,
  and reads the run from the Pod's `agentloop.io/loop` and `agentloop.io/issue`
  labels and its `agentloop.io/run-ts` and `agentloop.io/session`
  annotations, which the dispatcher sets. Such a caller may only:
  - read its prompt and acpx-config, write its output and stderr, read its
    output back, and record the agent that finally ran in its acpx-config, all
    for its own run;
  - save and restore the session snapshot of its own acpx session;
  - pull and push the agent credential, unless every worker uses the model
    proxy (`--model-proxy-worker-url`, #1585).

  It may not stage a prompt, or touch another run, even of the same issue,
  another session's snapshot, or another issue's or loop's run. Every message
  of a stream is checked, not only the first. A Pod without the two
  annotations was dispatched by an older leader; it is limited to its loop and
  issue, and the leader logs a warning for it.
  Workers on Liqo virtual nodes get the same token: Liqo requests it from the
  local API server for the local Pod.

Two consequences of the copy:

- The token is never refreshed, so it is requested for the Job's deadline plus
  the termination grace and a 30 minute margin. If the API server caps token
  lifetimes (`--service-account-max-token-expiration`) below the longest run,
  long runs fail when the token expires. Neither kube-apiserver nor k3s sets a
  cap by default.
- The worker binary must be at least as new as the leader. A worker binary
  from before #1540 ignores `RUNSTORE_TOKEN_FILE`, sends no token, and fails on
  its first RPC. The shipped job template sets no image, so workers run the
  leader's image; only a template that pins an older image is affected.

The `TokenReview` needs the leader's ServiceAccount bound to the built-in
`system:auth-delegator` ClusterRole (`contrib/k8s/agentloop.yaml`,
`agentloop-auth-delegator`). Without it every worker token is rejected, so no
worker can reach the RunStore.

Every RunStore request must name exactly one run directory: the loop and the
run timestamp have to be plain path segments (letters, digits, `.`, `_`, `-`)
and the issue a positive number. Anything else is refused for every caller,
so a crafted run timestamp can neither reach another run nor leave the data
directory.

The leader itself never calls the RunStore: it stages prompts and config and
reads results directly on its PVC. So no gRPC caller at all may stage a
prompt (`PutPrompt`).

### Repo-triggered jobs

Beyond per-issue agent workers, a loop can run a Job when watched files in the
repo change — a repo-committed, operator-pinned, policy-clamped Job dispatched
from a git change (issue #1209). It is off by default and gated by an operator
pin plus a restricted ServiceAccount. See
[`docs/repo-triggered-jobs.md`](docs/repo-triggered-jobs.md).

### The acpx queue directory is Pod-local

A PV-free worker's `$HOME` is a per-Pod `emptyDir`, so everything under
`$HOME/.acpx` — including the queue-owner locks acpx writes per session under
`$HOME/.acpx/queues/` — is private to that Pod.

That isolation matters. Each lock holds the **PID** of the process that owns the
session's queue, and acpx identifies a stale lock's owner by PID alone: no host,
no boot id, no start time. A PID is only meaningful inside the Pod that wrote it,
so a lock visible across Pods would let the next worker SIGTERM — then SIGKILL —
a PID that now belongs to *its own* freshly-started agent, killing it within a
second of startup and leaving 0 tokens and an empty `output.json` (issue #783).
A per-Pod `$HOME` rules that out: a worker only ever sees locks it wrote itself.

The conversation record a run resumes from (`$HOME/.acpx/sessions/`) does need to
survive across Pods; it persists through the leader's RunStore, not a shared
volume — see "Wind-down and environment-snapshot resume".

#### Why the emptyDir is at `.acpx`, not at `.acpx/queues/`

This is the trap the 2026-07-12/13 outage taught us and it is worth spelling
out: the mount point most people reach for first — the queue directory itself —
is the **wrong** one.

acpx's `ensureQueueDir()` calls `fs.mkdir(baseDir, {mode: 0o700})` **and then
`fs.chmod(baseDir, 0o700)`** on every start. `chmod` is permitted to the file's
owner or to root, nobody else. Kubernetes creates an `emptyDir` owned by
**root**; `fsGroup` only adds group ownership (2777 root:fsGroup). Mount that
directly at `$HOME/.acpx/queues/` and acpx — running as uid 1000 — can write
inside it but cannot chmod it. It gets `EPERM`, the queue-owner child process
(spawned detached with `stdio:"ignore"`, so its stderr is discarded) dies
silently, and every run fails with `Session queue owner failed to start`. That
was the fleet-wide outage.

Mounting one level up at `$HOME/.acpx` sidesteps it without a root container:
the emptyDir is world-writable, so acpx creates `queues/` inside it as the
worker's own uid, owns it, and its chmod succeeds. Sessions are then nested
back by `subPath`, addressing the same directory the PVC already holds.
Chowning the volume from a root init container would also work but is rejected
on purpose: it would need root in a Pod that otherwise never has it.

### Worker image

The worker image (`containers[0].image` in the `agentloop-job-template`
ConfigMap) must already contain the agent CLIs the run launches: `acpx`
(pinned by `pnpm-lock.yaml`) and whichever agent CLI `acpx` runs (Claude,
Codex, Gemini, …). The worker container runs `agentloop run-issue`, which forks
those CLIs inside the worker Pod, so they need to be on its `PATH`.

The `agentloop` binary itself does **not** need to be baked into the worker
image. The PodSpec template ships an `inject-agentloop` init-container that
copies `agentloop` out of the leader image into a shared `emptyDir` mounted
in the worker container at `/agentloop-bin`. To make the worker actually run
that **injected** binary (rather than one baked into its own image), point the
daemon at it with `--worker-binary /agentloop-bin/agentloop`; the dispatcher
then sets the worker's `command[0]` to that path. With the flag set, a custom
`workerImage` — to pin a specific `acpx` version, add tooling or shrink the
image — only needs to provide the CLIs.

If `--worker-binary` is left empty, the worker runs `agentloop` from the same
path the **leader** runs from (`os.Executable()`, e.g. `/usr/local/bin/agentloop`),
which only works when the worker image carries the binary at that path — as the
default `ghcr.io/guettli/agentloop:latest` image does. Custom worker images
should set `--worker-binary /agentloop-bin/agentloop` so the injected binary is
used regardless of the image.

For the repo-side story — how a repo declares its toolchain via
`.devcontainer/devcontainer.json` (ships) or a setup script
(planned) — see [`docs/dev-environment.md`](docs/dev-environment.md).

### Auth handover

The leader does not pass forge tokens through Job env or args (anyone with
`get jobs` would then read them). The leader loads `agentloop-secrets` with
`envFrom`; the worker PodSpec template does **not** (issue #1541). It picks
the few keys a worker needs out of the same Secret with `secretKeyRef`, so
everything else in it stays leader-only:

* `GITHUB_TOKEN` / `GITEA_TOKEN` / `FORGE_TOKEN` — in `agentloop-secrets`,
  loaded by the leader Deployment and referenced **by key** from the worker
  PodSpec template. Rotating is one `kubectl apply`.
  With a GitHub App configured on the leader, GitHub loops' workers take a
  short-lived per-repo token from the leader instead and the worker template
  must carry **no** forge token at all. See
  [worker secrets](docs/worker-secrets.md#forge-token-per-run-github-app-tokens-in-progress-1623).
* **Never `envFrom: agentloop-secrets` in the worker template.** A worker runs
  an untrusted agent; `envFrom` would hand it `AGENTLOOP_TOKEN_ENC_KEY`,
  `AGENTLOOP_WEBHOOK_SECRET`, `CLICKHOUSE_DSN`, any `*_ADMIN_TOKEN` and
  whatever else the leader's Secret holds. `agentloop doctor --profile worker`
  (check `isolation.worker`) fails when one of those reaches a worker, or when
  a ServiceAccount token is mounted.
* Workers run as their own `agentloop-worker` ServiceAccount with no RBAC, and
  the dispatcher sets `automountServiceAccountToken: false` on every worker Pod
  regardless of the template: the leader's `agentloop` ServiceAccount can read
  Secrets and create Jobs.
* `AGENTLOOP_TOKEN_ENC_KEY` — in `agentloop-secrets`, loaded by the leader
  Deployment only; workers must not receive it (see above). A base64-encoded 32-byte
  AES-256 key that seals each Web UI user's personal forge token at rest on
  the `repo-data` PVC (see the "Web UI" note in README.md). Generate one
  with `openssl rand -base64 32`. Leaving it unset disables the interactive
  UI's per-user actions; **rotating it invalidates every stored token** and
  users reconnect. Example:

  ```yaml
  apiVersion: v1
  kind: Secret
  metadata:
    name: agentloop-secrets
    namespace: agentloop
  stringData:
    GITHUB_TOKEN: ghp_...
    AGENTLOOP_WEBHOOK_SECRET: ...
    AGENTLOOP_TOKEN_ENC_KEY: "Wf3v...=="   # openssl rand -base64 32
  ```
* Agent CLI credentials — **Claude** (and Codex) live under `$HOME` on the
  leader's `repo-data` PVC, not in a `Secret`: each PV-free worker pulls the
  fleet-global credential (`runstore.CredentialEntries` = `.claude`,
  `.claude.json`) from the leader's RunStore at startup and pushes any in-run
  refresh back, so every worker uses the same login as the leader. The push
  is restricted to `.claude/.credentials.json` (`runstore.CredentialPushEntries`):
  the leader drops every other entry and refuses symlinks and hardlinks, so an
  untrusted worker cannot write anywhere else in the leader's `$HOME`
  (issue #1542). `.claude.json` and the setup-token file flow leader → worker
  only. A worker on the model proxy (#1585) pulls and pushes none of this. Claude in
  particular uses an OAuth token the CLI refreshes in place, which a static
  `Secret` value cannot represent. **Gemini is different**: it authenticates
  from a `GEMINI_API_KEY` env var delivered by the `agentloop-worker-env`
  Secret (an instance-level `-env` Secret injected on every worker), not a
  synced `$HOME/.gemini` file — Google ended consumer Gemini CLI OAuth
  (2026-06-18), so an AI Studio API key is the only option. See "Agent
  authentication" below.

The agentloop binary itself acts as the git credential helper (installed
per-clone via `agentloop git-credential`), so a worker Pod running the same
image at the same path resolves push credentials transparently.

#### SSH deploy-key alternative (issue #603)

The HTTPS-token path above is the shipped default and the only zero-setup path
for public repos. For a private-repo fleet you can instead point git at an SSH
deploy key uploaded to the repo. Doing so removes the agentloop binary from the
push-time auth path entirely, which eliminates the failure class tracked by
issue #603: when the credential-helper string in `$HOME/.gitconfig` pointed at
a bare-name binary the PVC no longer carried, every authenticated git op
silently aborted before acpx ever ran.

Trade-offs vs the token path:

| Dimension                | HTTPS token (default)                                     | SSH deploy key                                                        |
|--------------------------|-----------------------------------------------------------|-----------------------------------------------------------------------|
| Setup for public repos   | Zero — the image works out of the box                     | Requires generating and uploading a key per repo                      |
| Least-privilege scope    | Fine-grained PAT can be repo-scoped                       | Per-repo by construction (write access is a checkbox at upload)       |
| Multi-repo support       | One token covers many repos                               | One key per repo — fleet with N repos needs N keys and N mounts       |
| Rotation                 | `kubectl apply` the new Secret; agentloop picks it up     | Generate new key, upload, remove old; no expiry to force cadence      |
| Delivery                 | env var via `secretKeyRef` (one key, not the whole Secret) | file mount at `~/.ssh/id_ed25519` (mode 0400) + `known_hosts`         |
| Host-key verification    | N/A (TLS w/ system CA bundle)                             | Preseed `known_hosts` from a ConfigMap                                |
| Coupling to agentloop    | git push calls back into `agentloop git-credential`       | git shells out to `ssh` directly — agentloop is not in the auth path  |
| Blast radius on leak     | Fleet-wide token → every repo it can reach                | One repo                                                              |
| Failure observability    | Empty stream, "could not read Username" — the #597 shape  | Loud: `Permission denied (publickey)` / `Host key verification failed`|
| API access (PR / issue)  | Same token doubles for the forge API                      | Deploy keys are git-only — you still need `GITHUB_TOKEN` for the API  |

**Wiring.** Under SSH the `GITHUB_TOKEN` stays in `agentloop-secrets` for the
forge API path (issue/PR CRUD, mirror sync, rate-limit polling); only git
clone/fetch/push flips to SSH.

1. Generate an Ed25519 keypair and upload the **public** key as a deploy key on
   the repo (Settings → Deploy keys → Add key, tick "Allow write access" for
   push-capable prompts).

   ```sh
   ssh-keygen -t ed25519 -N '' -C agentloop -f agentloop_deploy
   ```

2. Create the Secret with the **private** key and a ConfigMap with the forge's
   `known_hosts` line:

   ```sh
   kubectl -n agentloop create secret generic agentloop-ssh \
     --from-file=id_ed25519=agentloop_deploy

   ssh-keyscan github.com > known_hosts
   kubectl -n agentloop create configmap agentloop-ssh-known-hosts \
     --from-file=known_hosts
   ```

3. Mount both into the worker container (`agentloop-job-template` ConfigMap):

   ```jsonc
   "env": [
     { "name": "HOME", "value": "/home/agentloop" },
     { "name": "XDG_CACHE_HOME", "value": "/data" },
     // Pin the key + known_hosts explicitly so ssh cannot pick up a
     // stray identity from elsewhere in HOME and so host-key
     // verification is not relaxed to accept-new.
     { "name": "GIT_SSH_COMMAND",
       "value": "ssh -i /etc/agentloop-ssh/id_ed25519 -o IdentitiesOnly=yes -o UserKnownHostsFile=/etc/agentloop-ssh/known_hosts" }
   ],
   "volumeMounts": [
     { "name": "data",          "mountPath": "/data" },
     { "name": "home",          "mountPath": "/home/agentloop" },
     { "name": "agentloop-bin", "mountPath": "/usr/local/bin/agentloop", "subPath": "agentloop" },
     { "name": "ssh-key",       "mountPath": "/etc/agentloop-ssh/id_ed25519", "subPath": "id_ed25519", "readOnly": true },
     { "name": "ssh-hosts",     "mountPath": "/etc/agentloop-ssh/known_hosts", "subPath": "known_hosts",  "readOnly": true }
   ]
   ```

   ```jsonc
   "volumes": [
     { "name": "data",          "persistentVolumeClaim": { "claimName": "repo-data" } },
     { "name": "home",          "emptyDir": {} },
     { "name": "agentloop-bin", "emptyDir": {} },
     { "name": "ssh-key",       "secret":    { "secretName": "agentloop-ssh", "defaultMode": 256 } },
     { "name": "ssh-hosts",     "configMap": { "name": "agentloop-ssh-known-hosts" } }
   ]
   ```

4. Rewrite `https://<host>/` to `git@<host>:` globally so every clone agentloop
   makes routes through SSH regardless of the repo's stored `repoURL`. Do it
   once per Pod (e.g. an initContainer that appends to
   `$HOME/.gitconfig`, or bake the rewrite into a custom worker image):

   ```sh
   git config --global url."git@github.com:".insteadOf https://github.com/
   ```

   With the rewrite in place agentloop's per-clone credential helper is
   dormant — the SSH-form remote never triggers it.

The commented-out fragment in
[`contrib/k8s/agentloop.yaml`](contrib/k8s/agentloop.yaml) mirrors this shape;
uncomment it and drop the credential-helper section to switch a fleet over.

### Private worker images

The default worker image (`ghcr.io/guettli/agentloop:latest`) is public, so a
plain `kubectl apply` works without registry credentials. A per-repo worker
image — set via the repo's `workerImage` field in the Web UI's **Add repo**
form, or by replacing `containers[0].image` in the `agentloop-job-template`
ConfigMap — is often private, in which case the kubelet returns
`ImagePullBackOff` until a matching pull secret is reachable from the worker
Pod.

Create the registry secret once, with a PAT scoped to `read:packages` (ghcr.io)
or the registry's equivalent read-only role. If you enable the devcontainer
layer cache (`--envbuilder-cache-repo`) and set no `--envbuilder-cache-secret`,
the same `ghcr-pull` token is reused as envbuilder's push/pull credential for
the cache repo, so extend the PAT with `write:packages` — a pull-only token
would let the build read the cache but fail to push new layers. The cache
repo's **namespace must belong to the token's own account**: GHCR only lets an
account create packages under its own namespace, so a token of account `alice`
cannot push to `ghcr.io/bob/…` (it fails `DENIED: create_package`, even with
`write:packages`). Without a cache repo the token stays read-only. See
**Devcontainer layer cache** below.

```bash
kubectl -n agentloop create secret docker-registry ghcr-pull \
  --docker-server=ghcr.io \
  --docker-username="$GHCR_USERNAME" \
  --docker-password="$GHCR_TOKEN"
```

Then attach it at one of two scopes:

* **Worker PodSpec only** (recommended). Add `imagePullSecrets` inside the
  PodSpec JSON in the `agentloop-job-template` ConfigMap so it covers only the
  worker Pods — the leader image stays unaffected:

  ```jsonc
  "serviceAccountName": "agentloop-worker",
  "imagePullSecrets": [{ "name": "ghcr-pull" }],
  "containers": [ /* ... */ ]
  ```

  The dispatcher passes the PodSpec through verbatim (see
  `internal/k8s/dispatcher.go`), so the field is forwarded onto every Job it
  creates without further code changes.

* **ServiceAccount**. Add `imagePullSecrets` to the ServiceAccounts instead.
  Kubernetes then propagates the field onto every Pod the SA backs. The
  daemon runs as `agentloop` and the workers as `agentloop-worker` (issue
  #1541), so set it on **both** to cover the daemon Deployment and the worker
  Jobs:

  ```yaml
  apiVersion: v1
  kind: ServiceAccount
  metadata:
    name: agentloop
    namespace: agentloop
  imagePullSecrets:
    - name: ghcr-pull
  ---
  apiVersion: v1
  kind: ServiceAccount
  metadata:
    name: agentloop-worker
    namespace: agentloop
  imagePullSecrets:
    - name: ghcr-pull
  ```

  Pick this scope when the leader image is also private — otherwise the
  PodSpec scope keeps the credential surface smaller.

The ready-to-apply manifest at
[`contrib/k8s/agentloop.yaml`](contrib/k8s/agentloop.yaml) carries both
attach points as commented-out fields; uncomment the one you want.

### Worker operations

* **Replicas.** `daemon` runs a single Pod and owns a `ReadWriteOnce` PVC plus
  the RunStore server, so keep it at one replica with `strategy: Recreate` — do
  not scale it past one.
* **Worker concurrency.** The leader still enforces every prompt's
  `concurrency:` ceiling, just by counting Jobs labelled
  `agentloop.io/loop=<name>` rather than by counting processes on a host.
  A prompt with `concurrency: 1` therefore caps to one worker Pod across
  the entire cluster.
* **Worker timeouts.** A Job's `activeDeadlineSeconds` is the prompt's
  `timeout` (Go duration) plus `Dispatcher.WatchdogGrace()` plus a 60 s lead.
  The grace is the wall-clock a worker may legitimately spend *outside* the
  agent's budget: the unschedulable grace (120 s) plus an image pull (60 s), a
  `terminationGracePeriod` (120 s) for PV-free (grpc-backend) workers, and
  600 s for devcontainer workers, whose image is built inside the Pod before
  the agent starts. The leader's hung-agent watchdog uses the same grace, so
  the three deadlines stay ordered — worker wind-down, then watchdog, then the
  Kubernetes wall — see **Wind-down and environment-snapshot resume** below.
  Before issue #1327 the watchdog compared against the bare `timeout` while the
  deadline carried these margins, so on a devcontainer repo it escalated
  healthy runs to `NeedSupervisor` minutes before their own wind-down.
* **No background commands for Claude.** A `claude` run gets
  `CLAUDE_CODE_DISABLE_BACKGROUND_TASKS=1`. Its Bash timeouts are sized to the
  run's budget: `BASH_MAX_TIMEOUT_MS` is half of it, and
  `BASH_DEFAULT_TIMEOUT_MS` is 10 minutes or that half, whichever is lower.
  A command that never ends on its own therefore still stops with time left.
  The config's `env` or the worker's environment can set any of these
  instead. By default Claude Code moves a command that hits its
  2-minute timeout to the background. A one-prompt run that then ends its turn
  "waiting" for that command ends the run, and the command dies with the Pod.
  sharedinbox#1348 lost a commit that way, because its pre-commit hook ran a
  long check. With these settings, a command that times out stops, and the
  agent sees the result in the same turn.
* **Failed leader.** When the leader Pod dies mid-tick, the new leader
  reconciles on its first tick: it lists every running Job and treats any
  whose issue no longer carries the matching InProcessLabel as an orphan.
* **PVC backups.** Back up `repo-data/` as you would any stateful volume.

### Devcontainer layer cache

Repos in devcontainer mode (`devcontainer: true`) build their image inside the
worker with `coder/envbuilder`. Without a cache every run rebuilds from scratch
(~8 min observed). The cache is **off by default**: there is no default cache
repo. To enable it, set `--envbuilder-cache-repo` to a registry repo
(`host/path`, no tag) you own and can push to. The dispatcher then points
envbuilder at it: it pushes the built layers (`ENVBUILDER_CACHE_REPO` +
`ENVBUILDER_PUSH_IMAGE`) and pulls them back next run. The cache key is
content-addressed over the `.devcontainer` definition, so unchanged
devcontainers reuse layers and differing ones never collide across source
repos. Use a repo only you can write to: every devcontainer worker runs the
layers it pulls from there.

* **Auth.** Push/pull uses the `--envbuilder-cache-secret` dockerconfigjson
  Secret (default `ghcr-pull`, above), fed to envbuilder via `DOCKER_CONFIG` on
  the writable `/data` volume rather than a read-only Secret mount (which
  envbuilder's temp-remount of `/` breaks on, issue \#1187). The token must be
  able to push to the cache repo. A failed push fails the run
  (`ENVBUILDER_EXIT_ON_PUSH_FAILURE`). Without a cache repo no credential is
  handed to the worker.
* **Forcing a fresh build.** Change the `--envbuilder-cache-repo` ref; leaving
  it empty disables the cache cluster-wide.

### Wind-down and environment-snapshot resume

PV-free workers carry no shared volume: the clone is created
fresh each run and `$HOME` is a per-Pod `emptyDir`. So when a worker is cut
short, the only state that survives is what it pushed to the RunStore. Issue
\#1200 makes the worker snapshot its **environment** — the acpx session tree
*and* the agent's working-tree delta — so the next run resumes instead of
restarting from zero.

How it works:

* **Wind-down (proactive).** The worker runs its own timer: at
  `timeout - 90 s` (`config.DefaultWindDown`) it cancels acpx, lets it flush,
  then snapshots the environment to the RunStore — well before the Job's
  `activeDeadlineSeconds` wall. The cut-short run is stamped
  `errorKind:"timeout"` on its output stream so the leader routes it to the
  `maxTimeouts` resume budget (not the crash budget).
* **Grace (headroom).** grpc worker Pods get `terminationGracePeriodSeconds:
  120` and an **additive** `activeDeadlineSeconds`
  (`timeout + WatchdogGrace() + 60`, so `timeout + 300 + 60` for a plain grpc
  worker), so Kubernetes cannot SIGKILL mid-snapshot. 120 s comfortably exceeds
  acpx's own 25 s shutdown grace plus the pack + upload. The leader waits out
  the same grace, so the wind-down is never pre-empted by an escalation
  (issue #1327).
* **Keying.** The snapshot is keyed by the **acpx session name**
  (`agentloop-<repo>-issue-<N>-<phase>[-gN]`), not the per-run directory, so a
  resumed run under a fresh run dir finds it. The generation suffix means a
  deliberate session reset starts clean rather than replaying a stale tree.
* **Restore.** The next run for that session unpacks the session tree into
  `$HOME/.acpx/sessions` and replays the code delta onto the fresh clone with
  `git apply --3way` (base-branch commits that landed meanwhile merge cleanly;
  a genuine conflict escalates rather than resuming on a broken tree).
* **Not timeout-only.** The snapshot also runs on the **reactive** path — any
  termination that delivers SIGTERM and honours the grace period: node drain,
  eviction, `kubectl delete pod`, or the `activeDeadlineSeconds` wall. There the
  run isn't marked a timeout, but the leader's crash/restart path resumes the
  same session and restore still fires. A clean successful run also saves the
  session (so a later same-session resume — e.g. PR feedback — reloads context).

Operator implications:

* The 90 s wind-down **reduces the agent's effective working time** by up to
  90 s. A prompt `timeout` at or below 90 s leaves no wind-down window, so the
  snapshot is disabled for that prompt (it falls back to Kubernetes' grace
  alone). Keep prompt timeouts comfortably above 90 s.
* Work is **not** preserved on a hard node crash (power loss, kernel panic,
  partition) — no SIGTERM, no grace — or on a shutdown window shorter than the
  grace (e.g. aggressive spot/preemptible reclaim that SIGKILLs before ~30 s).
  Only the last completed snapshot survives those. A dedicated
  preemption-notice watcher (poll the provider metadata endpoint and cancel
  acpx early, like the wind-down timer) was considered and declined: the
  shipped manifest schedules workers on on-demand nodes, so no reclaim notice
  is in play. If a spot/preemptible pool is ever adopted, revisit this — the
  provider notice window would need wiring into the same early-cancel path the
  `timeout - 90 s` wind-down uses.

### Guarding the worker environment

The worker Pod makes several implicit assumptions about its container image
and PodSpec — that `acpx` and every configured agent CLI resolve on `PATH`,
that `git` and the agentloop binary are launchable, that the git credential
helper actually returns a token, that `HOME` is writable, and that the basic
CLI tools agent prompts routinely reach for (`gh`, `rg`, `fd`, `grep`, `ls`,
`find`, `prek`/`pre-commit`, ...) are on `PATH`. When any of these break silently
(e.g. a gitops `PATH` override that puts a mutable dir first and drops a
symlink, or a custom `workerImage` that skips a package), the run does not
fail loudly: it produces an empty `output.json` and agentloop simply retries
forever. See issues #604 / #705 and the original incident #597.

`agentloop doctor` is the guard. It validates a fixed catalogue of assertions
against the ambient environment and exits non-zero on any failure; the shipped
manifest runs it as an initContainer, and it is meant to be pinned into
gitops CI too.

**At Pod startup.** The `agentloop-job-template` ConfigMap in
[`contrib/k8s/agentloop.yaml`](contrib/k8s/agentloop.yaml) ships a `doctor`
initContainer that runs after `inject-agentloop`. A broken environment then
fails the Pod at `Init:Error` with the failing assertion in logs, instead of
producing an empty run hours later. Adjust its `--agent` list to match the
`agents:` (or `agent:`) field of your repo's `acpx-config`; pass an extra
`--host` for each forge you push to; and — most importantly — pass
`--shadow-root <dir>` for any mutable directory (e.g. a PVC subPath, a
`/data/bin` you populate at boot) that your PATH puts ahead of the image's
own binaries. The check then fails if a required binary resolves under that
directory, which is exactly the incident-#597 shape. Use `--tool` to trim or
extend the basic-tools list (the default carries `gh, rg, fd, grep, ls, find,
prek|pre-commit, jq, curl, sed, awk, tar, gzip, ssh` — every tool the shipped
worker image installs; an entry may name `|`-joined alternatives that pass when
any one resolves, so `prek|pre-commit` is satisfied by either binary); the same list is enforced inside the worker at
preflight so a missing tool aborts before acpx runs and the failure is posted
to the issue with `errorKind=worker_preflight_failed`.

**In gitops CI.** The composite Action at
[`.github/actions/worker-doctor/action.yml`](.github/actions/worker-doctor/action.yml)
runs the same `agentloop doctor` against a rendered worker image and PATH
override. Pin it from your gitops repo as a required pre-merge check:

```yaml
- uses: guettli/agentloop/.github/actions/worker-doctor@main
  with:
    image: ghcr.io/guettli/agentloop:latest
    path: /data/bin:/usr/local/bin:/usr/bin:/bin
    hosts: github.com
    agents: claude
    shadow-roots: /data/bin
    # Under profile=ci a marker token is injected; under profile=worker
    # forge-token is required for the credential-helper check to pass.
    profile: ci
```

A gitops PR that adds a `PATH=/data/bin:...` env var then blocks on this
check, and the check fails with the exact assertion name (e.g.
`path.no-shadow: acpx resolves to /data/bin/acpx under shadow root
/data/bin`).

**At agentloop CI.** The same subcommand runs as the `doctor` step in
`.dagger/main.go`, so a change inside the agentloop repo itself that breaks
binary availability or the credential helper fails CI instead of shipping.
This is the observability counterpart to #602: prevent the failure, not just
surface it after the fact.

### Troubleshooting workers

The worker Pods that the daemon dispatches are short-lived Jobs, so their
failure modes are easy to miss — the Pod is gone by the time you look. The
three that bite most often:

* **Worker Pod stuck in `Init` / `FailedMount`.** A volume referenced by the
  `agentloop-job-template` PodSpec points at a ConfigMap or Secret that does
  not exist (typo, wrong namespace, not applied yet). `kubectl -n agentloop
  describe pod <worker>` shows the missing object in the events; cross-check
  every `configMap:` and `secret:` name in the template against
  `kubectl -n agentloop get configmap,secret`.
* **Worker Pod stuck in `ImagePullBackOff`.** The worker image is on a
  private registry but no matching pull secret is attached to the worker
  PodSpec or the `agentloop` ServiceAccount. See "Private worker images"
  above for the `kubectl create secret docker-registry` + `imagePullSecrets`
  wiring.
* **Job `DeadlineExceeded` with no agent output.** Either the Pod never
  reached the agent (image pull failure, volume mount failure, init container
  crash) or the agent started and hung. `kubectl -n agentloop describe pod
  <worker>` distinguishes the two: pull/mount failures show up in events,
  while a hung agent leaves the Pod `Running` until the deadline fires. In
  the latter case `kubectl -n agentloop logs <worker>` is where the agent's
  last output lives.
* **Agent runs but is unauthenticated.** A PV-free worker seeds `$HOME`
  (e.g. `/home/agentloop/.claude` for Claude) from the leader's fleet-global
  credential over the RunStore at startup. If that credential is missing — the
  leader itself is signed out, or the worker cannot reach the RunStore
  (`RUNSTORE_ENDPOINT` is wrong, or the leader logs `rejected worker token`) — the agent starts cleanly but acts as
  an anonymous user. Confirm the leader is signed in with the "Inspecting which
  account is logged in" one-liner under "Agent authentication" below; every
  worker inherits that account.

### IDE workspace templates

With `--workspace-templates` the daemon keeps one
[agent-sandbox](https://github.com/kubernetes-sigs/agent-sandbox)
`SandboxTemplate` per loop, named `agentloop-workspace-<loop>`, in the
daemon's namespace. Its Pod is built by the same code as the loop's worker
Pods, from the same Job-template ConfigMap, images, devcontainer setting and
the loop's `-env` / `-files` Secrets. A developer workspace claimed from it
therefore runs in the same environment as the agents working on that repo's
issues (#1516).

Each template is owned by the daemon's own Deployment, named by
`--workspace-owner-deployment` (env `AGENTLOOP_WORKSPACE_OWNER_DEPLOYMENT`,
required with `--workspace-templates`), and each loop's `SandboxWarmPool` by
its template. Uninstalling agentloop therefore garbage-collects both, and tools
that look for unmanaged objects (konmon, korphan) see them as managed (#1553).
The daemon reads the Deployment's UID at start and does not start if it
cannot; grant `get` on it in the daemon's Role:

```yaml
- apiGroups: ["apps"]
  resources: ["deployments"]
  resourceNames: ["agentloop"]
  verbs: ["get"]
```

The workspace Pod differs from a worker Pod in exactly these fields, and a test
(`TestWorkspacePodDiffersFromWorkerOnlyAsIntended`) enforces that list:

- **The main process** is the image's sshd (`/usr/local/bin/agentloop-sshd`,
  see "SSH in prebuilt images" below) instead of `agentloop run-issue …` (in
  devcontainer mode, the envbuilder init script). An image without it, or an
  sshd that exits, leaves the container up on `sleep infinity`.
  `restartPolicy` is `Always`, and the container declares port `ssh` (2222).
  In devcontainer mode `ENVBUILDER_SETUP_SCRIPT` first runs the sshd
  feature's root step.
- **Nothing that belongs to one agent run:** no `AGENTLOOP_ISSUE_*` env vars,
  no issue-level Secrets, no worker `terminationGracePeriodSeconds`. Paths are
  under `/data/workspace`.
- **No fleet credentials.** A developer gets a shell here, and the template is
  stored long-lived, so `TestWorkspaceCarriesNoFleetCredentials` checks all of
  the following in every mode:
  - The RunStore endpoint and token are left out everywhere, including the
    `clone-repo` init container.
  - Every Secret the Job template references itself is dropped, from every
    container and init container, because sidecars share localhost and
    volumes with the shell. That covers `envFrom` secretRefs,
    `valueFrom.secretKeyRef`, env values that interpolate those via
    `$(VAR)`, and every template volume except `emptyDir`, `configMap`,
    `downwardAPI`, `image` and `ephemeral`, together with its mounts. So a
    Secret, a projected SA token, a CSI secret store, a PVC (for example the
    leader's `repo-data`) or a network share does not reach the shell. In
    production that is `agentloop-secrets` (forge tokens, the SOPS age key)
    and `OTLP_JWT`.
  - No host access: `hostNetwork`, `hostPID`, `hostIPC`, `privileged` and
    `volumeDevices` are removed, and so are added capabilities outside the
    Pod Security Standards baseline set (`CHOWN`, `SETUID`, … are kept;
    `SYS_ADMIN`, `NET_ADMIN`, `NET_RAW` go).
  - Workspaces get **their own** convention Secrets, never the workers'. The
    worker levels hold agent credentials (model API keys, a loop's
    kubeconfig, mail passwords). Put what a workspace may see in these
    Secrets; each one is optional:

    | Secret | Delivered as | Scope |
    | --- | --- | --- |
    | `agentloop-workspace-env` | env vars (envFrom) | every loop's workspaces |
    | `agentloop-workspace-repo-<loop>-env` | env vars (envFrom) | this loop's workspaces |
    | `agentloop-workspace-files` | files under `/run/agentloop/secrets/instance/` | every loop (plain mode) |
    | `agentloop-workspace-repo-<loop>-files` | files under `/run/agentloop/secrets/repo/` | this loop (plain mode) |
  - No ServiceAccount token is mounted (`automountServiceAccountToken: false`).
    The loop's ServiceAccount can read Secrets and create Jobs.
  - hostPath volumes become `emptyDir`s of the same name. A developer then
    cannot write into a cache (GOCACHE, npm) that agents on the node build from.
  - No envbuilder layer cache: neither its push credential nor its env vars.
    A pushed layer would reach every agent build. With
    `--devcontainer-prebuild` the workspace runs the loop's prebuilt image
    instead (next section), which needs no credential at all.

Limits of this first step:

- **No checkout in plain mode.** `/data/workspace` exists but is empty, and
  a workspace cannot pick a branch.
- **Private repos clone through the daemon.** The `clone-repo` init container
  has no RunStore token and none of the agents' forge tokens (it gets only
  the workspace's own `-env` Secrets). A workspace created through the
  API therefore clones through the daemon's read-only git proxy (#1516 B3):
  the claim gives `clone-repo` `AGENTLOOP_WORKSPACE_GIT_URL`
  (`https://<agentloop>/workspace-git/<repo>`) and
  `AGENTLOOP_WORKSPACE_GIT_TOKEN` (the host is the daemon's first `https://`
  entry in `--origins`; without one there is no proxy). The token is an HMAC (derived from
  `AGENTLOOP_TOKEN_ENC_KEY`) over the repo name and an expiry one hour ahead;
  it lets the Pod fetch that one repo and nothing else. The proxy forwards
  only git's two fetch requests (`info/refs?service=git-upload-pack`,
  `git-upload-pack`) to the repo's forge URL with the daemon's forge token,
  which never leaves the daemon; pushes get 404. After the clone, `origin`
  points at the forge again: the developer pushes with their own credentials
  (VS Code Remote-SSH forwards git credentials; with plain ssh use
  `ForwardAgent` and switch `origin` to the SSH URL). Forge redirects and
  401/403 answers become 502, so git neither follows the forge nor prompts.
  The token stays in the claim and the Pod spec until the workspace is
  deleted, but expires after the hour; a Pod recreated later (node drain)
  falls back to the direct clone, which works for public repos only. Without
  `AGENTLOOP_TOKEN_ENC_KEY` there is no proxy, and only public repos clone.
  Every user of the web UI can create workspaces, so every user can read
  every managed repo this way.
- **Template init containers run without the template's Secrets.** An init
  container that needs them, like the `doctor` check in
  `contrib/k8s/agentloop.yaml`, fails in a workspace, and the workspace does
  not start. The vps template has no such init container.
- `networkPolicyManagement` is `Unmanaged`. A policy would be created where
  the Sandbox object lives, but Liqo runs the Pod on a virtual node's cluster,
  where it would not be enforced.

**When the template is written.** Only when what agentloop would write
changes; an unchanged template costs no API call. After a daemon restart each
template is written once more.

- An update replaces the spec and agentloop's labels. It keeps annotations,
  finalizers, ownerReferences and labels that others set.
- A template deleted or edited by hand is repaired on the next restart or the
  next change of the loop's environment, not before. A removed loop's
  template is not deleted.
- A failed write is logged as an error every tick and does not stop the
  loop's agents.

Requirements: the agent-sandbox CRDs in the daemon's cluster, and RBAC in its
namespace for `extensions.agents.x-k8s.io` `sandboxtemplates` (get, create,
update), `sandboxwarmpools` (get, create, update) and `sandboxclaims` (get,
list, create, delete, patch: `agentloop.io/last-active` for the idle timer),
and for `agents.x-k8s.io` `sandboxes` (get, patch: pause and resume, #1551),
and for `apps` `deployments` (get, on the daemon's own Deployment: the
templates' owner, #1553).

#### Workspaces in the web UI and API

A repo's **Workspaces** tab (and `GET/POST /api/v1/repos/{name}/workspaces`,
`DELETE /api/v1/repos/{name}/workspaces/{workspace}`) creates, lists and stops
workspaces (#1516, B1). Next to each template the daemon keeps a
`SandboxWarmPool` of the same name with no replicas; a workspace is a
`SandboxClaim` against it (named `ws-<loop>-<random>`, labelled
`agentloop.io/workspace=true`, owner and branch in annotations). With an empty
pool the agent-sandbox controller creates the workspace's Sandbox and Pod from
the template when the claim appears, and deletes them with the claim, their
owner. Listing and deleting only ever touch claims with agentloop's labels.

- **Branch.** The template's `clone-repo` init container clones
  `${AGENTLOOP_WORKSPACE_BRANCH:-<base branch>}`; a claim for another branch
  sets that variable on `clone-repo` (the template allows claims to set env
  vars, `envVarsInjectionPolicy: Overrides`). `Overrides` lets a claim set
  or replace any env var of any container in the workspace Pod, so only the
  daemon's ServiceAccount may create SandboxClaims in its namespace: grant
  `sandboxclaims` create to no one else there.
  Branch names are checked against a conservative subset of git's rules. The
  environment is the loop's prebuilt image, built from the base branch's
  `.devcontainer/`, whatever branch is checked out.
- **Status.** A workspace is ready when the claim's `Ready` condition is.
  While it is not, a container stuck in its Pod is reported instead of the
  controller's generic reason, e.g. `clone-repo: CrashLoopBackOff` with
  `fatal: Remote branch … not found`.
- **Stop** deletes the claim (with a UID precondition, so it is exactly the
  claim checked to be the loop's workspace), and the Pod and everything not
  pushed is gone.
- Creating a workspace before the loop's pool exists (the daemon writes it on
  the loop's next tick) answers 409. A failed agent-sandbox call answers 502;
  the details are in the daemon log. 503 means workspaces are not enabled.
- Any signed-in user may create and stop workspaces; an API token needs the
  `act` scope (listing: `read`).

- **State survives the Pod (#1551).** The workspace template turns the
  worker template's `emptyDir` volume `data` into a `volumeClaimTemplate`:
  each workspace Sandbox gets its own PVC `data-<workspace>`, owned by the
  Sandbox and deleted with it, i.e. with the workspace. `/data` holds the
  checkout (`/data/workspace`) and, as the worker template sets
  `HOME=/data/home`, the home with the sshd host key, shell history and
  `~/.ssh`. `bin`, `cache` and the `home` volume (mounted at
  `/home/agentloop`, not `$HOME`) stay `emptyDir`. A new Pod of the same
  workspace (an eviction, which `failedPodPolicy: Recreate` now replaces,
  also with `--workspace-ephemeral`; or a later suspend/resume) finds all of
  it again: `clone-repo` writes `.git/agentloop-workspace-cloned` after a
  complete clone and skips cloning when it is there, so it never removes a
  checkout (a clone killed halfway has no marker and is redone). Flags:
  `--workspace-storage-class` (default: the cluster's default class; on the
  guettli fleet `liqo`, required for Pods on Liqo virtual nodes, which the
  template prefers), `--workspace-data-size` (10Gi, checked at start),
  `--workspace-ephemeral` (back to `emptyDir`). A PV binds the workspace to
  the node it first ran on. Workspaces created before this keep their
  `emptyDir`; the template's `volumeClaimTemplatesPolicy` stays
  `Disallowed`, which only concerns templates a claim adds.

- **Pause and resume (#1551).** *Pause* (`POST …/workspaces/<ws>/suspend`)
  sets the workspace's Sandbox to `operatingMode: Suspended`: agent-sandbox
  deletes the Pod and keeps the PVC; the claim then reports
  `Ready=False SandboxSuspended`, shown as *paused*. Only workspaces with a
  PVC are paused (409 otherwise). *Resume* (`…/resume`) patches the owner's
  current SSH keys and a fresh clone token into the Sandbox's Pod template
  (its env is otherwise frozen at creation, so a removed key would work
  again) and sets it `Running`: a new Pod on the PVC's node, usually ready
  within seconds. Connecting through the tunnel resumes a paused workspace
  by itself (owner only; 409 `workspace-starting`), and `agentloop
  ssh-proxy` retries for up to 3 minutes, printing *workspace is starting*;
  VS Code needs `remote.SSH.connectTimeout` 180 for that. The daemon needs
  `get`/`patch` on `sandboxes.agents.x-k8s.io`.
- **Idle timer (#1551).** Every minute the daemon pauses a ready workspace
  with no open SSH tunnel whose last activity is older than
  `--workspace-idle-timeout` (default 2h; 0 never pauses). Activity is the
  daemon's count of open tunnels plus the time the last one closed, written
  to the claim as `agentloop.io/last-active` so a restart does not reset it;
  after a restart nothing is paused before a full timeout has passed. An
  open tunnel counts however quiet it is (a VS Code window left open keeps
  its workspace running); the daemon pings each tunnel every 30 s and ends
  one whose client stops answering (a laptop gone to sleep). The decision
  and the start of a new tunnel share a lock, so a connect never lands on a
  workspace being paused; it finds it paused and resumes it. Workspaces
  without a PVC are never paused.

#### SSH into a workspace

`ssh` reaches a workspace through the daemon over HTTPS (#1516, B2); there is
no SSH port on the cluster's edge and no gateway service:

```
ssh ─ProxyCommand: agentloop ssh-proxy─▶ wss://<daemon>/api/v1/repos/<repo>/workspaces/<ws>/ssh
    ─▶ daemon (token, owner) ─TCP─▶ <workspace Pod IP>:2222 (sshd)
```

- **Keys.** Users store public keys in the Workspaces tab (`/api/v1/ssh-keys`;
  files under `<webui dir>/ssh-keys/`). A new workspace gets its owner's keys:
  the claim sets `AGENTLOOP_SSHD_AUTHORIZED_KEYS` on the template's first
  container, and `agentloop-sshd` writes them to
  `$HOME/.agentloop-sshd/authorized_keys`, next to `$HOME/.ssh/authorized_keys`.
  A running workspace keeps the keys it started with.
- **Tunnel.** The endpoint upgrades to a WebSocket and copies bytes to the Pod's
  sshd. SSH runs end to end between the client and that sshd; the daemon sees
  only ciphertext. It takes only a bearer token with the `ssh` (or `act`) scope
  of the workspace's owner; browser cookies are refused. The daemon dials the
  Pod IP directly, so it needs network access to the nodes the workspaces run
  on (on the guettli fleet the Liqo node p16 is reachable from vps).
- **Login name.** sshd without root only lets its own user log in. The
  launcher adds `agentloop-user=<login>` to the version banner
  (`VersionAddendum`); the daemon reads it once per Pod and the Web UI puts it
  into the ssh target and link it shows for each ready workspace, or into the
  per-workspace block for repo names that do not fit a host alias:

  ```
  Host ws-acme-1a2b3c
    User vscode
    ProxyCommand agentloop ssh-proxy --server https://agentloop.example.com acme ws-acme-1a2b3c
    StrictHostKeyChecking accept-new
    UserKnownHostsFile ~/.ssh/known_hosts_agentloop
    ServerAliveInterval 30
  ```
- **One block per daemon (B4, #1546).** With `--host-alias %n` the proxy
  reads repo and workspace from the host alias `<prefix>--<repo>--<ws>`
  (`%n` is the host as given to ssh; workspace names never contain `--`, so
  the repo is everything up to the last `--`). One wildcard block per daemon
  then covers every workspace, including ones created later; *SSH access*
  and `agentloop login` show it:

  ```
  Host agentloop.example.com--*
    ProxyCommand agentloop ssh-proxy --server https://agentloop.example.com --alias-prefix agentloop.example.com --host-alias %n
    StrictHostKeyChecking accept-new
    UserKnownHostsFile ~/.ssh/known_hosts_agentloop
    ServerAliveInterval 30
  ```

  A workspace's *Connect* button then shows `ssh <login>@<prefix>--<repo>--<ws>`
  and an *Open in VS Code* link,
  `vscode://vscode-remote/ssh-remote+<login>@<prefix>--<repo>--<ws>/data/workspace`,
  which Microsoft's Remote-SSH opens without any per-workspace config. The
  link only names a host; it carries no token and changes no file.
  - **Prefix.** By default the host of the daemon's public origin (the first
    https `--origins` entry), lowercase, with a non-default port as
    `-<port>` (`localhost-8080`), so several daemons get distinct prefixes
    without configuration. `--ssh-alias-prefix` (`AGENTLOOP_SSH_ALIAS_PREFIX`)
    sets a shorter one (`acme`); long aliases can push a `ControlPath` with
    `%h` past the 104-byte socket limit. Allowed: `a-z 0-9 . -`, no `--`
    (else prefix `acme` would be a prefix of `acme--foo`, and `Host acme--*`
    would catch the other daemon's aliases); an origin host with `--`
    (punycode) needs the flag. The SPA reads it from
    `GET /api/v1/server-info` (public); `agentloop login` gets it with the
    login and warns when `~/.ssh/config` already sends the prefix elsewhere
    (`ssh -G`). Blocks name `--alias-prefix` explicitly; the flag's default
    stays `agentloop`, so blocks from before #1546 keep working.
  - Only lowercase repo names get an alias: VS Code lowercases the host of a
    `vscode-remote` URI, and repo names are case-sensitive. Other names of
    letters, digits, `.`, `_` and `-` get the per-workspace block below (its
    host is the workspace name) and a link to that host. Names with other
    characters get no SSH instructions: nothing quotes a `ProxyCommand` the
    same way for `/bin/sh` and Windows OpenSSH.
- **Client download.** The image carries a small `agentloop` (only `login`,
  `ssh-proxy`, `version`; about 7 MB, `cmd/agentloop-client`) for linux,
  darwin and windows on amd64 and arm64, built in the Dockerfile's `clients`
  stage into `/agentloop/clients`. The daemon serves it, unauthenticated, at
  `/downloads/agentloop/<os>/<arch>` as `agentloop` (`agentloop.exe`), so a
  developer gets a client of the daemon's own version without access to the
  private repo. *SSH access* shows the `curl` and PowerShell commands; they
  download next to the old binary and rename over it, since rewriting a
  running or signed binary in place fails. `agentloop login` prints the
  block with its own absolute path, because an IDE started from the desktop
  often lacks `~/.local/bin` in its `PATH`. A
  file fetched with `curl` carries no macOS quarantine flag; one downloaded
  with a browser needs `xattr -d com.apple.quarantine agentloop`.
- **Login.** `agentloop login --server https://agentloop.example.com` sets up
  a machine in one step, also over ssh (no local browser needed). It shows a
  code; the user opens `/cli-login` in the Web UI, types the code and
  approves. The daemon then mints a token with only the `ssh` scope (90 days)
  for that user, adds the machine's public key (the first of
  `~/.ssh/id_ed25519.pub`, `id_ecdsa.pub`, `id_rsa.pub`, or `--ssh-key`) to the
  user's keys, and hands the token to the CLI, which writes
  `~/.config/agentloop/tokens/<server>` (0600) and prints the daemon's block.
  - The code is typed, never part of a link: a prefilled link would let
    whoever started a login get it approved by sending the link to a
    signed-in user. The page shows the computer's name, where the login was
    started from and the key fingerprint, and warns before approving.
  - Approval needs a browser session (a token cannot approve logins) and a
    same-origin JSON request: `lookup` and `decide` refuse other content
    types and cross-origin requests (`http.CrossOriginProtection`), since
    SameSite=Lax alone lets sibling subdomains post with the cookie.
  - `start` and `poll` (`/api/v1/cli-login/…`) are unauthenticated; the
    device code (32 random bytes, kept only as a hash) is the poller's
    secret, and the token is handed out once. Pending logins live in memory
    for 10 minutes, at most 5 per client address and 200 in all (more get
    429); a daemon restart drops them. A token approved but never collected
    is revoked when its login is cleaned up.
  - Revoking the token does not remove the key it added; remove it under
    *SSH access*.
  - The CLI talks https only (plain http to localhost), sends only a parsed
    OpenSSH public key, and gives up on a server that does not answer within
    30 seconds.
- **Client.** `agentloop ssh-proxy` reads the token for `--server` and never
  one of another server (#1546): `--token-file`, else
  `~/.config/agentloop/tokens/<host>[_<port>]` (what `agentloop login`
  writes; an IDE often starts `ssh` without the shell's environment), else
  `$AGENTLOOP_TOKEN` only when `$AGENTLOOP_SERVER` is the same server. The
  old single file `~/.config/agentloop/token` is no longer read; run
  `agentloop login` once. The file is named after the host in `--server`;
  the hand-made-token command in *SSH access* uses the browser's host, so
  log in with the same URL the browser uses (an internal URL or a
  non-ASCII host spelled differently gives another file name). The Web UI can also mint a 90-day `ssh` token by
  hand.
- **Network.** Nothing limits port 2222 to the daemon yet: anything that can
  reach a workspace Pod (other Pods, agent workers included) can reach its
  sshd, which accepts only the owner's keys. A NetworkPolicy in the daemon's
  namespace would not help on the guettli fleet: workspaces run on Liqo
  virtual nodes, and Liqo 1.2 does not reflect NetworkPolicies to the remote
  cluster. It needs a policy in each remote cluster's offloaded namespace.

### Prebuilt devcontainer images

In devcontainer mode a worker normally runs coder/envbuilder, which builds the
repo's `.devcontainer/` into the container before the agent starts. That takes
minutes on every run, layer cache or not (about 3 minutes for sharedinbox on
vps). With `--devcontainer-prebuild` the daemon builds each loop's
devcontainer once and runs workers, and the IDE workspace template, from the
result (#1516, A3):

1. Every tick, a devcontainer loop computes a key: the git tree SHA of
   `.devcontainer/` on the base branch, from the leader's clone cache. The key
   becomes the whole repo tree instead (and changes with every commit) when the
   build may read files outside the directory: a JSON file in it contains a
   `..` path segment (`".."`, `"../x"`, `"./.."`), it holds a symlink, or a
   JSON file is too large to inspect.
2. The daemon adds the envbuilder image, the cache repo, the fallback image,
   the template's `ENVBUILDER_*` / `KANIKO_*` env, the version of the sshd
   feature (below) and the ISO week. The week
   means base images and devcontainer features are refreshed weekly, as the
   layer cache's 7-day expiry did before. While the new week's image is being
   built, workers keep running last week's image of the same devcontainer.
3. If the daemon has an image for that key, the worker runs it by digest, with
   its embedded `/.envbuilder/bin/envbuilder` as entrypoint and the cache
   Secret as `imagePullSecret`. envbuilder finds its marker file, skips the
   build, and runs the lifecycle and init scripts as usual.
4. If not, the daemon starts a Job `agentloop-prebuild-<key>-<loop>` and the
   worker builds with envbuilder as before; nothing waits for a prebuild. Each
   loop runs one prebuild at a time: while an older key's Job is still running,
   the new one waits, and finished Jobs of old keys are deleted.
   - **The Job:** it clones exactly the keyed commit, and the init container
     `devcontainer-sshd` adds the sshd feature to that clone (below). Its one container,
     `build`, runs envbuilder with `ENVBUILDER_PUSH_IMAGE` under
     `agentloop envbuilder-build`, which ends the log with the pushed image
     (`ENVBUILDER_CACHED_IMAGE=<repo>@<digest>`, on stderr after envbuilder's
     output). envbuilder's own cache probe
     (`ENVBUILDER_GET_CACHED_IMAGE`) is not used: it reassembles the image from
     cached layers and can name a digest that was never pushed. The supervisor
     also ends the step once the push succeeded when envbuilder then hangs, as
     it does on nodes where AppArmor blocks signals inside a container (see
     package `internal/envbuilderrun`).
   - **When it finishes:** the daemon reads the log's last `ENVBUILDER_CACHED_IMAGE=` line (only an
     image in the cache repo is accepted) and records the digest in
     `<data dir>/prebuilt-devcontainer-images.json`. That record is what the
     daemon trusts. It also tags the digest `prebuilt-<loop>-<key>`, but only
     so a registry's garbage collector leaves the image alone (it has no tag
     of its own; kaniko moves the repo's `:latest` with every push). The tag is never read back, because every
     devcontainer worker holds the push credential and could move it.
5. Every 10 minutes the daemon checks that a recorded image is still in the
   registry. A deleted image is dropped and rebuilt instead of failing every
   run with ImagePullBackOff.
6. A failed prebuild is logged once and kept, so you can read it. It is
   deleted and retried after an hour, doubling with each further failure up to
   a day. So does a Job that cannot be created, and a Job that succeeded but
   whose log names no image. An error reading the log or setting the tag only
   delays collecting by a minute.

The prebuild Pod is the loop's devcontainer Pod with the same credential
removal as an IDE workspace: no template Secrets, no convention Secrets, no
host access, no ServiceAccount token. It keeps the layer-cache credential,
since pushing is its job. No container of it gets a RunStore token: it never
calls the RunStore. Repo code runs in it (Dockerfile `RUN`
steps, lifecycle scripts) as in any devcontainer worker; a lifecycle script
that needs a Secret fails the prebuild, and workers then keep building with
envbuilder.

#### Taking an issue over from the agent

When the agent has finished an issue and its PR is open, **Open in IDE** on
the issue page (`POST /api/v1/loops/{loop}/issues/{number}/takeover`) pauses
the agent on that issue and creates a workspace for the caller with the PR
branch checked out (#1516 B3). Work there, push to the PR branch with your
own git credentials, then **Hand back to the agent**
(`POST …/handback`, optional `message`, `deleteWorkspace`).

- **What the hold blocks.** While the meta key `dev-hold` is set, the loop
  starts no run on the issue and does not merge, update or retarget its PR:
  starting a prompt, PR feedback, CI gates and CI fixes, auto-merge and
  conflict fixes, mention answers, chat resumes and parked queues all skip
  it, and `dispatch` refuses as a backstop. PR comments that arrive in the
  meantime are not lost; they go to the agent with the handback.
- **When it is offered.** Only from the state the handback can return to:
  the issue is on a code prompt's output label with PR feedback enabled
  (`maxPRFeedback > 0`), its code PR is open on the issue's agent branch,
  no agent lock exists (in Kubernetes mode a lock names a Job and cannot be
  probed, so any lock counts as a run), and it is not escalated. The web UI
  and the loop share one process: the check and the hold write happen under
  a per-issue mutex that `dispatch` also takes, and a dispatch in the last
  minute counts as a run whose lock is not written yet.
- **How the agent continues.** The handback is the meta key `dev-handback`.
  The next PR-feedback poll of that prompt resumes the coding session (same
  session name, so the conversation is kept) on the PR branch's current
  head, with a prompt section naming the developer, the commit range
  (`git log -p <takeover head>..<forge head>`) and the message, plus any PR
  feedback that arrived. Before that run the code delta is removed from the
  session's environment snapshot (`run-sess-<session>/session.tar.gz`), so
  only the conversation is restored and no older agent edit is replayed
  over the developer's commits. The prompt tells the agent to check out the
  PR branch and push to it. The feedback budget does not hold a handback
  back; the cost cap does. While the issue stays on that output label, no
  next prompt starts on it before the handback is delivered. A handback
  whose PR was merged or closed meanwhile is dropped. A takeover before
  delivery, then a second handback, merges both.
- **Who.** Taking over and handing back need the `act` scope. Anyone with it
  may hand back, but only the user who took the issue over may have the
  workspace deleted with it. The handback message goes into the agent's
  prompt like a chat message, without the forge's username allowlist.
- **Limits.** Unpushed work does not reach the agent. If a lane already moved
  the issue to its in-process label when the hold was written, its dispatch
  is refused; the PR-feedback lane moves the issue back to the output label,
  other lanes leave it on in-process until the handback. Gemini runs do not resume their
  session (runissue.go), so the conversation is not kept there. Workspaces
  of loops without devcontainer mode have no checkout and no sshd.

#### SSH in prebuilt images

Every prebuilt image also carries an OpenSSH server for IDE workspaces
(#1516, A4); workers run the same image and never start it. The prebuild's
`devcontainer-sshd` init container (`agentloop devcontainer-sshd`) writes the
local devcontainer feature `agentloop-sshd` next to the repo's
`devcontainer.json` (found as envbuilder finds it, honouring
`ENVBUILDER_DEVCONTAINER_DIR` / `_JSON_PATH`) and adds it to its `features`.
The clone is the prebuild's own, so the repo is not changed. Where envbuilder
reads no `devcontainer.json` (`ENVBUILDER_DOCKERFILE_PATH` set, none found, or
one it cannot parse) the step logs why and the image is built without sshd.

The feature (`internal/devcontainersshd/feature/`) installs `openssh-server`
(apt, apk, dnf, microdnf or yum; host keys the package generated are removed)
and two scripts:

- `/usr/local/libexec/agentloop-sshd-prepare`, the workspace's
  `ENVBUILDER_SETUP_SCRIPT` (run as root before envbuilder switches to the
  workspace user, before a setup script the template has). It unlocks that
  user's account (`!` → `*` in `/etc/shadow`; sshd refuses key logins to a
  locked account), removes the `tty` group (an unprivileged sshd hands the pty
  to it and fails with `chown(/dev/pts/N, uid, 5): Operation not permitted`)
  and creates `/run/sshd`. This happens at start, not at build: envbuilder
  installs features in name order, so the repo's own features, which may still
  create the user, run after this one.
- `/usr/local/bin/agentloop-sshd`, the workspace's main process. It runs sshd
  in the foreground as the workspace user, no root needed, on
  `$AGENTLOOP_SSHD_PORT` (2222): public keys only, from
  `$HOME/.ssh/authorized_keys` (the workspace's `HOME`, `/data/home`, not the
  home in `/etc/passwd`); a per-workspace host key under
  `$HOME/.agentloop-sshd/`; sftp via `internal-sftp`; TCP forwarding on.
  Sessions get the container's environment (`SetEnv`; values with a newline,
  `"` or `\` are left out), so a developer's shell has the agent's `HOME`,
  `PATH`, `GOCACHE` and so on. An sshd older than OpenSSH 7.8 runs without
  `SetEnv`.

The keys come from AgentLoop (see *SSH into a workspace*), and the version
banner names the login user. The feature is added with the option
`contentHash` set to the hash of its files: envbuilder's layer cache keys a
local feature's install step on its `RUN` line only, so without it a changed
feature would reuse the previous install layer. Without a RunStore clone (envbuilder clones by itself) there is no
checkout to add the feature to, and the image has no sshd.

Flags:

| Flag | Meaning |
| --- | --- |
| `--devcontainer-prebuild` | turn the above on |
| `--envbuilder-cache-repo` | registry repo (`host/path`, no tag) you own, for envbuilder's layer cache and the prebuilt images; no default (empty means no layer cache), and `--devcontainer-prebuild` refuses to start without it |
| `--envbuilder-cache-secret` | `kubernetes.io/dockerconfigjson` Secret that may push to that repo; default `ghcr-pull` |

If your nodes pull `ghcr.io` through a mirror that does not serve private
ghcr repos, put the cache repo in a registry the nodes reach directly (for
example a private repo in that mirror), with its own push user in a separate
Secret passed as `--envbuilder-cache-secret`.

The daemon needs `get` on the cache Secret, `pods/log`, and `create`, `get`
and `delete` on Jobs; the vps Role already grants these.

Limits:

- All loops share one cache repo and one push credential, and every
  devcontainer worker has that credential on `/data`. Code running in one loop
  could therefore push poisoned layers into the shared layer cache that
  another loop's build later uses. This was already true before prebuilds.
  Per-loop (later: per-customer) repos and credentials fix it.
- A worker runs the image of the base branch's devcontainer. A branch that
  changes `.devcontainer/` is not built from that change; workers already
  start from the base branch.
- Old `prebuilt-*` tags are never deleted.
- The workspace template picks up a new image one tick after the workers do.

## Other Kubernetes distributions

The manifest above is plain Kubernetes. Only two things differ between
distributions: the default `StorageClass` that backs the PVC, and how the
image reaches the cluster — the published `ghcr.io` image works anywhere with
registry egress, otherwise use your distribution's load command (e.g.
`k3s ctr images import`, `kind load docker-image`). Check your distribution's
docs for both.

## Optional: expose the web UI

The `agentloop daemon` already serves the Web UI, the CI trace viewer and the
webhook receiver on `:8080`. To reach it from outside the cluster, put a
`Service` and `Ingress` in front of that port with TLS terminated by your
ingress controller, and set `--passkey-domain` and `--origins` to the public hostname —
WebAuthn refuses non-HTTPS origins other than `localhost`.

`serve` needs the same `CLICKHOUSE_DSN` the daemon does (it serves the CI viewer
too, and refuses to start without it), and it exposes the same probe endpoints —
wire them the same way:

```yaml
livenessProbe:
  httpGet: { path: /livez, port: http }
readinessProbe:
  httpGet: { path: /readyz, port: http }
```

`/livez` checks nothing external, so a ClickHouse or forge outage cannot
restart the Pod; `/readyz` checks the config DB and the passkey store, so a Pod
that cannot authenticate anyone leaves the Service endpoints instead of serving
broken logins. Both are unauthenticated (the kubelet carries no session cookie)
and leak nothing beyond `ok` or a store error.

## Webhooks

Forge webhooks (README "Webhooks") wake the tick loop on the `daemon`, which
owns the HTTP server — a labelled issue is picked up within seconds rather than
waiting for the next `--interval` tick.

The `--interval` tick is a **safety net**, not the primary trigger: when
webhooks are wired, a labelled issue is picked up within seconds and the tick
only backstops what emits no webhook (cooldown expiry, idle/stuck alert windows,
watchdog/infra timeouts, missed deliveries, and CI states from forges that do
not deliver check events). So a longer interval is safe for reactive work but
adds up to one interval of latency to those time-based items — most visibly the
stuck-loop alert, whose window is often shorter than an hour.

The daemon has **three** on-demand wake sources that make the interval a
backstop rather than the clock everything runs on:

1. **Forge webhooks** — a labelled issue, a comment or a CI status wakes the
   affected loop (above).
2. **Web UI activity** — an action in the SPA (including sending a repo-chat
   message) wakes its loop so the dispatch happens in seconds, not on the next
   tick.
3. **Worker Job completion** — a k8s watch over the daemon's worker Jobs
   (`app.kubernetes.io/name=agentloop-worker`) wakes the owning loop the moment
   a Job reaches a terminal state — including a crash, timeout, OOM or
   unschedulable Pod, not just a clean completion — so a finished run is
   finalized (its reply / result appended) within seconds instead of on the next
   tick (issue #1287). The watch reconnects with backoff after each stream end
   (the API server closes idle watches after a few minutes) and dedups the
   several `MODIFIED` frames a Job emits so each completion wakes at most once.
   This is what takes repo-chat latency from ~10 min of tick lag down to
   seconds plus the agent's own runtime.


### The webhook secret, end to end

There are **two** places a webhook secret can be configured, and they are easy
to confuse:

1. **`AGENTLOOP_WEBHOOK_SECRET`** (daemon env, from the `agentloop-secrets`
   Secret) — the **daemon-wide** secret. This is the one that normally matters.
2. **`webhook_secret`** on a single repo (`webhookSecret` field on the
   repo's row in the config DB, editable via the Web UI's **Add repo**
   form) — an **optional per-repo override**. It is empty for almost every
   repo, and empty means "use the daemon-wide secret", **not** "webhooks off".

On startup the daemon resolves, per repo:

```
signing/verification secret := per-repo webhook_secret  (if set)
                             := AGENTLOOP_WEBHOOK_SECRET  (daemon-wide fallback)
                             := <none> → deliveries are rejected 401 "no_secret"
```

When the resolved secret is non-empty **and** a public base URL is known
(`--webhook-base-url`, defaulting to the first `--origins` entry), the daemon
**auto-installs** the hook on each repo at `<base>/webhooks/<repo>`, signed with
that secret (`mirrors.go` `ensureWebhookInstalled` → `tracker.EnsureWebhook`,
idempotent). If `AGENTLOOP_WEBHOOK_SECRET` is unset the daemon logs
`webhook auto-install disabled (deliveries will 401)` and every repo falls back
to the tick alone. Auto-install needs the elevated `*_ADMIN_TOKEN` (issue #313);
a bot without `admin:repo_hook` fails install and the repo stays tick-only —
*unless* the hook is already installed (by an earlier run or by hand), in which
case deliveries keep arriving and the repo is reported as wired on the strength
of those deliveries, not of the failed install (issue #964).

Full path in the reference deployment:

```
AGENTLOOP_WEBHOOK_SECRET (operator secret store)
  → Secret agentloop-secrets → Deployment envFrom
  → daemon os.Getenv → cfg.DefaultWebhookSecret
  → ensureWebhookInstalled auto-installs the forge hook, signed with it
  → handleWebhook verifies each delivery against it (per-repo override wins)
```

### Where configuration lives

| Setting | Source of truth | Set via | Inspect with |
| --- | --- | --- | --- |
| repoURL, usernames, prompts, per-repo `webhook_secret` | config DB `--config-db` (`/data/config.db`) | the web UI or `/api/v1/repos` | `agentloop config show <repo>` |
| `AGENTLOOP_WEBHOOK_SECRET`, forge tokens | `agentloop-secrets` Secret (env) | your secret tooling → `kubectl apply` | `kubectl -n <ns> get secret agentloop-secrets` |
| `OTLP_JWT` — the per-tenant EdDSA JWT the otelhouse gateway verifies. **Required for any telemetry to leave the Pod**: without it the gateway rejects every export and traces, metrics and logs are silently lost (telemetry never fails the work, so nothing crashes — you just see no data) | `agentloop-secrets` Secret (env) | your secret tooling → `kubectl apply` | `kubectl -n <ns> get secret agentloop-secrets` |
| `CLICKHOUSE_DSN` — read-back for the CI viewer and `/explore`. Points at otelhouse's **shared** ClickHouse as the read-only `agentloop_ro` user (row policies on `ResourceAttributes['tenant']` may scope it), not a private cluster. Optional | `agentloop-secrets` Secret (env) | your secret tooling → `kubectl apply` | `kubectl -n <ns> get secret agentloop-secrets` |
| `OTEL_EXPORTER_OTLP_*`, `OTEL_RESOURCE_ATTRIBUTES`, `AGENTLOOP_LOG_FORMAT`, `AGENTLOOP_LOG_LEVEL` | Deployment container `env` | edit the Deployment manifest | `kubectl get deploy agentloop -o yaml` |
| `--interval`, `--config-db`, `--origins`, `--webhook-base-url` | Deployment container args | edit the Deployment manifest | `kubectl get deploy agentloop -o yaml` |

### Reading run history from inside the Pod

`retro` and `status` are read-only and safe to run against the live PVC:

```bash
kubectl -n agentloop exec deploy/agentloop -- agentloop retro --since 7d
```

Both resolve `--repo-data` to `/data/agentloop` when they detect a Pod
(`KUBERNETES_SERVICE_HOST`), the same way `--config-db` resolves to
`/data/config.db`. Pass `--repo-data` explicitly only for a non-standard mount.
A resolved directory that does not exist is an error rather than an empty
report, so a wrong path cannot read as "the cluster did nothing" (issue #971).

Configuration and credentials are deliberately separate stores: repo config
migrated into the config DB (issue #329 lineage), but secrets stay in the
Kubernetes Secret. An empty `webhook_secret` in the DB tells you nothing about
whether webhooks work — that is decided by the daemon-wide secret plus a
successful auto-install.

### Is a repo's webhook actually wired?

Do **not** read the config DB `webhook_secret` column to answer this — it is
empty for healthy repos. Use, in order of reliability:

- `mirrorRegistry.webhookStatusFor(repo)` → `(ok, reason)` — the authoritative
  wired state; `reason` explains a failure (`auto-install failed: …`,
  `AGENTLOOP_WEBHOOK_SECRET unset on the daemon`, `no webhook-base-url …`). It is
  what the UI should surface (issue #713). A signature-verified delivery seen in
  the last 7 days reports `(true, "")` regardless of the install outcome: an
  arriving webhook proves the hook exists and points here, whereas the install
  attempt is only a proxy for that (issue #964). The last delivery is persisted
  per repo in `repo-data/<repo>/webhook-delivery.json`, so the proof survives a
  Pod roll — that matters because a hook installed by an earlier run keeps
  working while a since-expired `*_ADMIN_TOKEN` fails every re-install.
- `cat /data/agentloop/<repo>/webhook-delivery.json` — when the last verified
  delivery arrived, straight from the PV.
- Daemon logs: one `webhook installed for repo <name>: …` line per repo at
  startup, or the `auto-install disabled` warning.
- Metric `agentloop_webhook_received_total{loop,event}` on `/metrics` — proves
  deliveries are actually arriving. A flat series while the repo has activity is
  a silent delivery outage; a flat series on an idle repo is expected.

## Auto-deploy with keel

> **Not what this project's own production does any more.** The reference
> deployment moved off keel to an **exact version tag** pinned in a separate
> GitOps repo (gitops#491): a merge builds and tags `:vX.Y.Z`, Renovate opens and
> auto-merges the pin bump, and Flux — tracking a CI-gated `released` ref, not
> `main` — applies it. That trades keel's ~1-minute roll for a deploy that is
> reviewable, revertable as one commit, and gated on CI having passed on the exact
> sha. keel below remains a perfectly good option if you want the simple path and
> control the cluster; just know that "merge to `main` deploys" is then true of
> *your* setup and not of this repo's.
>
> Believing it was still true of this repo is how the fleet ran five versions
> behind for days with a fix already built in the registry (#1415).

A merge to `main` triggers CI to publish a new `:latest` digest to
`ghcr.io/guettli/agentloop`. To roll the Pod onto that digest without a manual
`kubectl rollout restart`, install [keel](https://keel.sh/) in the cluster and
add these annotations to the agentloop `Deployment`:

```yaml
metadata:
  name: agentloop
  namespace: agentloop
  annotations:
    keel.sh/policy: force            # roll when the :latest digest changes
    keel.sh/trigger: poll
    keel.sh/pollSchedule: "@every 1m"
```

keel polls GHCR from inside the cluster, so no CI credentials need to leave
the cluster. It honours the Deployment's update strategy. The shipped manifest runs a single
`daemon` Pod on a `ReadWriteOnce` PVC, so it uses `strategy: Recreate` — the old
Pod releases the PVC before the new one starts. (Because the leader also hosts
the RunStore, "Rolling the daemon without losing in-flight runs" below covers
how a rollout avoids cutting workers off mid-run.)

Docs-only pushes (changes confined to `*.md` / `LICENSE`) still get a
monotonic `vX.Y.Z` tag, but the workflow retags the existing `:latest`
digest instead of rebuilding. keel sees no digest change and does not roll
the Pod, so leader ticks are not interrupted by README edits.

After CI finishes a version bump, watch the new Pod come up and confirm its
running image digest matches the freshly built `:latest`:

```bash
kubectl -n agentloop get pod -l app=agentloop -w
kubectl -n agentloop get pod -l app=agentloop \
  -o jsonpath='{.items[0].status.containerStatuses[?(@.name=="agentloop")].imageID}'
```

With `@every 1m` polling, keel typically rolls within a minute of the digest
appearing in GHCR.

The Web UI's `/changelog` page shows the last 100 commits baked into the
running image plus the history of every image digest this daemon has ever
booted under. The commit list is embedded at build time by
`scripts/dump-changelog.sh` (invoked from `docker/Dockerfile`); the install
history is an append-only JSON file at `<repo-data>/install-history.json`,
so install history survives the Pod being replaced. Both are behind the same
session/bearer auth as the rest of the UI (issue #864).

## Rolling the daemon without losing in-flight runs

Whatever rolls the leader `Deployment` — keel on a `:latest` digest change, or a
pinned-tag bump applied by Flux (see the note under "Auto-deploy with keel") — the
leader also **hosts the RunStore gRPC server** that PV-free worker Pods dial for
every save (prompt, config, output, session snapshot, credential; see "Worker
Jobs"). Because the `agentloop-runstore` `Service` (`:8090`) selects
`app=agentloop`, its only endpoint is the leader Pod itself, so a naive rollout
tears the RunStore out from under any worker that is mid-run. On the single-Pod
`daemon` setup this cannot be fixed at the Service level: the `ReadWriteOnce`
`local-path` PVC forces `strategy: Recreate` and rules out giving the RunStore
its own `Deployment` (an RWO volume is mountable by only one node), so the
RunStore cannot outlive the daemon process. Three layers keep an in-flight run
intact across a rollout anyway (issue #1228, root cause A):

1. **Drain (leader side).** On `SIGTERM` the daemon stops ticking but keeps the
   RunStore serving while in-flight worker Jobs finish, then exits — so a rollout
   that lands on an active run lets it complete against the current RunStore
   instead of dropping it. Bounded by `RUNSTORE_DRAIN_TIMEOUT` (a Go duration;
   **unset or `<=0` disables draining**). Idle rollouts drain on the first poll
   (no delay); the cost — up to the timeout of extra rollout latency, plus Web UI
   downtime since the UI server has already stopped — is paid only when a run is
   actually in flight.
   - **`terminationGracePeriodSeconds` must exceed `RUNSTORE_DRAIN_TIMEOUT`**, or
     the kubelet SIGKILLs the Pod mid-drain (which degrades to layer 2). The
     shipped manifest uses `RUNSTORE_DRAIN_TIMEOUT: 60s` with
     `terminationGracePeriodSeconds: 90`.
   - With `Recreate`, the new Pod cannot start until the draining old Pod
     releases the PVC, so the drain window is also how long the new leader waits
     — deliberately, so runs finish before the cutover.
2. **Reconnect (worker side).** A run that outlasts the drain window does **not**
   fail. The worker's RunStore client waits for the channel to recover
   (`WaitForReady` + a fast 500 ms→5 s reconnect backoff, so it re-resolves the
   Service DNS and picks up a new ClusterIP), and its long-lived `output` /
   `stderr` streams buffer-and-replay across the restart (the server truncates on
   reopen, so the replay reproduces the exact bytes). A unary save carries a 60 s
   timeout so a *permanently*-down RunStore still fails fast at worker startup
   rather than hanging to the Job's `activeDeadlineSeconds` (issue #1237).
3. **Observe.** Both layers log via `slog` (exported over OTLP), so a
   rollout-during-run is auditable and countable (issue #1256):
   - Leader, per rollout: `runstore drain: waiting for in-flight workers` /
     `runstore drain: no in-flight workers; shutting down`.
   - Worker, only when layer 2 fires: `runstore stream reconnected; replayed
     buffered output` (tagged `stream=output|stderr`, `loop`, `issue`) and
     `runstore call parked while the channel recovered`. In steady state these
     are silent, so any occurrence is a real rollout-during-run.

**Tuning.** Raise `RUNSTORE_DRAIN_TIMEOUT` toward a typical run length to let
more runs finish cleanly (at the cost of slower rollouts and longer UI gaps), or
lower it to prioritise deploy speed and lean on layer 2. Set it to `0` (or unset
it) to disable the drain and rely on the worker reconnect alone. This is
independent of worker wind-down (see "Wind-down and environment-snapshot
resume"), which protects a worker that is itself terminated; the drain protects a
worker whose *RunStore* is restarted under it.

## Agent authentication

agentloop and the agent CLI authenticate independently and store their
credentials in different places. Mixing the two up is the most common source
of confusion when an operator asks "which Claude account is this Pod
actually using?".

| Subject              | Credential                            | Where it lives                              |
|---|---|---|
| agentloop → forge    | `GITHUB_TOKEN` / `GITEA_TOKEN` / …    | `agentloop-secrets` `Secret` (env var)      |
| agent CLI → provider | OAuth token (Claude subscription) | A file under the leader's `$HOME` on the `repo-data` PVC (each worker gets a copy over the RunStore) |
| agent CLI → provider | API key | An env var from a `Secret` on the worker (e.g. `agentloop-worker-env`) |

The rest of this section focuses on the **agent** half. For the forge half,
see README "Running" (agentloop reuses the forge CLI's own resolution).

### Which mode to use

- **Hosted / SaaS: API keys only.** A hosted AgentLoop must not store or
  forward its customers' Claude subscription logins. It runs every customer on
  an API key: the customer's own, or one per customer with a spend limit
  (decided 2026-11-26, #1516, #1585).
- **Self-hosted: either.** An operator running AgentLoop for their own repos
  can use their own Claude subscription login (the rest of this section) or an
  API key.

An API key works today: put `ANTHROPIC_API_KEY` in `agentloop-worker-env`
(see "Injecting secrets into workers"). `ANTHROPIC_AUTH_TOKEN` is for
gateways such as OpenRouter (see "Routing through OpenRouter"). It outranks the
subscription login, and the subscription preflight is skipped. The catch: the
key is then in the worker's environment, so the agent can read it. #1585 moves
it into a proxy in the daemon, so it never enters a worker Pod.

### Where the Claude credential lives, and why

For Claude (the common case here), the CLI maintains an **OAuth token** at
`$HOME/.claude/.credentials.json`, plus profile data at `$HOME/.claude.json`.
It is **not** stored in the `agentloop-secrets` `Secret` — that Secret only
holds the forge token.

The credential lives on the PVC for one specific reason: it is an
interactive Claude Max subscription login that the CLI **refreshes in place**
via its embedded `refreshToken`. A static value pasted into a `Secret` could
not self-refresh and would silently go stale once `expiresAt` passes.
Keeping the file on the PVC lets the CLI rewrite it whenever a refresh
happens, and the next agent run picks the rotated token up automatically.

acpx's persistent session store (`$HOME/.acpx/sessions/`) sits under
`$HOME` on the same PVC, so a re-auth and any in-flight agent sessions
survive Pod restarts together.

**This requires the leader's `$HOME` to be on persistent storage.** The shipped
manifest mounts the leader's `$HOME` from the `repo-data` PVC (a `subPath`), so
the credential and sessions survive rollouts. PV-free worker Pods keep `$HOME` on
a per-Pod `emptyDir`; they pull the fleet-global credential from the leader's
RunStore at startup and push any in-run refresh back, so every worker uses the
leader's login without ever mounting its volume.

### Inspecting which account is logged in

The agent CLIs do not surface the signed-in account on stdout, so the only
way to confirm which Claude account a Pod is using is to read the
credential files directly. From a workstation with `kubectl` access:

```sh
POD=$(kubectl -n agentloop get pod -l app=agentloop -o jsonpath='{.items[0].metadata.name}')
kubectl -n agentloop exec "$POD" -c agentloop -- \
  sh -c 'grep -oE "\"emailAddress\": *\"[^\"]*\"|\"subscriptionType\":\"[^\"]*\"" \
         "$HOME/.claude.json" "$HOME/.claude/.credentials.json" 2>/dev/null'
```

The relevant fields:

- `oauthAccount.emailAddress` in `.claude.json` — the email behind the
  signed-in account.
- `subscriptionType` (and the related `rateLimitTier`) in
  `.credentials.json` — which plan is in effect (e.g. `max5x`, `pro`).

Run this before you trust a deployment to do real work: every agent run is
billed against the signed-in account, and the CLI itself does not surface which
one is which. The leader's credential file is authoritative — each worker pulls a
copy from the leader's RunStore — so checking it on the leader Pod answers the
question for every worker Job it will dispatch.

### Re-authenticating when it breaks

A valid token auto-refreshes from `refreshToken` whenever `expiresAt`
passes; agentloop and acpx never touch it. A *broken* auth — usually a
revoked refresh token, a corrupted file, or a `home` volume that was reset —
needs a fresh interactive login. `exec` into the Pod with a TTY, start the
agent CLI interactively, and run its login flow:

```sh
POD=$(kubectl -n agentloop get pod -l app=agentloop -o jsonpath='{.items[0].metadata.name}')
kubectl -n agentloop exec -it "$POD" -c agentloop -- claude
# inside the Claude session, run the slash command:
#   /login
```

The login flow writes a fresh `.credentials.json` to `$HOME/.claude/` on the
leader's PVC, so it survives the next Pod restart and the next worker Job picks
it up from the leader's RunStore — no Deployment rollout required. (For non-Claude
agents, substitute the equivalent login command from that CLI; the same
"interactive login writes a file under `$HOME`" shape applies.)

### Long-lived setup-token mode (experimental, not the recommended path)

Everything above describes the **subscription OAuth session** — the default and
recommended mode. There is a second mode: a long-lived token from
`claude setup-token`, which Claude Code reads from `CLAUDE_CODE_OAUTH_TOKEN`.
It is valid for about a year, so it turns "reconnect whenever the session
lapses" into one deliberate rotation a year. It still bills against the Claude
subscription, not per-token API usage.

It is **experimental and off by default.** The entry points 404 unless the
daemon sets `AGENTLOOP_CLAUDE_SETUP_TOKEN=experimental`, and no manifest here
enables it. Whether driving Claude Code under agentloop with a setup-token stays
within the subscription's intended use is an open question for the operator to
settle; until it is, `claude auth login` / `.credentials.json` remains the
documented path.

How it works, once enabled:

### Reading the token back, and what happens when that fails

A minted token is printed to a terminal exactly once, so capturing it is the
part that can cost a real credential — and did, twice, on 2026-10-03 (#1456).
Two mechanisms make that safe, and a third makes a failure recoverable.

- **The screen is replayed, not the stream.** The CLI's renderer positions words
  with cursor moves instead of spaces, advances rows without newlines, and on a
  repaint omits any cell whose character already matches the screen. Pattern
  matching the bytes therefore yields a token that is subtly wrong but still the
  right shape — which would park every loop on a credential that cannot work.
  The daemon replays the stream into a row buffer (`internal/webui/vtscreen.go`)
  and reads the token off a rendered row. The replay is checked against tmux on
  captured streams; anything it cannot model is recorded and the capture refused.
- **The token is used before it is trusted.** One real request is made as that
  token and nothing else, and must return a value only the model could produce.
  An invalid token answers `401 OAuth access token is invalid` before any
  generation, so the failing case is free. Nothing becomes the fleet credential
  without that answer — which is also what catches a token the capture read
  short, since no amount of rendering can detect a stream that stopped mid-token.
- **Nothing searches the stream before rendering it.** The renderer places the
  token's cells with cursor motion, so the token can be complete on screen while
  appearing nowhere in the byte stream in any flattening. A pre-render text gate
  looking for the prefix is what discarded a minted credential on 2026-10-05 --
  the capture written by that very failure rendered the token perfectly. The
  poll loop throttles on the buffer having grown, never on its content, and the
  cleanup that removes staged copies of a live credential renders too.
- **A capture is readable without shell access.**
  `GET /api/v1/claude-auth/setup-token/captures` lists them and
  `.../captures/<name>` returns one as the screen the CLI drew, plain text, to
  an authenticated operator. Recovering the 2026-10-05 capture took root SSH to
  the node and a hand-written script; a safety net the operator cannot reach is
  not one. The failure message names that URL.
- **The token's prefix is `sk-ant-oat`, matched the way the CLI matches it.**
  `sk-ant-oat01` was assumed when the feature shipped and never checked against
  a real token. (A recovered capture later showed a real token DOES start
  `sk-ant-oat01-`, so that constant was not what broke the mint — see the
  pre-render gate above. Matching the CLI's own way is still the right rule: it
  does not pin the digits, and neither should this.) Two
  artifacts in the binary settle it: its own predicate is digit-agnostic
  (`(e)=>e.startsWith("sk-ant-oat")`), while its own secret-detector rule shows
  the structure, `sk-ant-(?:oat|ort)\d{2}-[\w-]{20,}` — so two digits really are
  part of a token's prefix, and what the CLI declines to pin is their value.
  Matching it digit-agnostically accepts `oat01`, `oat02` and whatever comes
  next; `ort` is a sibling family the CLI refuses locally, and the shape check
  still rejects it.
- **Nothing is thrown away.** Before verification, the capture is written to
  `$HOME/.agentloop/staged-setup-tokens/token-<stamp>.json` (0600). If the
  daemon cannot read the screen at all, the raw terminal output goes to
  `capture-<stamp>.pty` with a rendered `capture-<stamp>.screen.txt` beside it —
  so the token is recoverable by eye and can be pasted into the same card. Both
  failure messages name the file. This happens on **every** failed submit, with
  no test of whether anything in the bytes looks like a token: gating it on
  recognising the token is what destroyed a credential on 2026-10-05, because
  the recogniser was the thing that was wrong. A safety net may not share a
  premise with the failure it catches. Once a token becomes the live credential,
  every staged copy of it is deleted.

That directory is deliberately **outside** `$HOME/.claude`: `runstore`'s
`agentCredentials` packs that whole directory into the credential blob every
PV-free worker pulls, and an unverified token must not be shipped fleet-wide.


- **Minting always needs a human, and there are two ways to do it.** `claude
  setup-token` requires a browser and a one-time consent, so nothing here is
  unattended. Both ways live in the "Long-lived token" card on the Web UI's
  Reconnect page:
  - **Mint on the daemon** (preferred). The daemon runs `claude setup-token`
    itself under a pty, hands you the Anthropic sign-in link, and takes the
    authorization code back. The token goes from the terminal straight into the
    `0600` store — it is never shown to you, never in a clipboard, never in a
    scrollback. It is also the only way to get a *sourced* expiry (below), when
    the CLI prints its validity line — if it does not, you get the same
    labelled estimate a blank paste would give you, and nothing breaks.
  - **Paste one you minted elsewhere.** Run the command wherever you have a
    browser and paste the `sk-ant-oat…` token it prints. Slightly worse on
    both counts above, but it cannot fail for environmental reasons, so it is
    the path that always works.
- **Storage and delivery reuse the existing credential path.** The token is
  written to `$HOME/.claude/.agentloop-setup-token.json` (mode `0600`) on the
  leader's PVC. That is inside the directory the RunStore credential blob
  already packs, so PV-free workers receive it with the same `GetCredential`
  pull as `.credentials.json` — no new RPC, no second Secret. It is injected
  into the agent child's environment only; it never enters the daemon's own
  environment.
- **Precedence is why `.credentials.json` can stay in place.** Claude Code
  ranks `CLAUDE_CODE_OAUTH_TOKEN` above the `/login` session, including when
  that file is present but expired, so storing a token switches the fleet over
  immediately and removing it reverts. An operator-supplied
  `ANTHROPIC_API_KEY` / `ANTHROPIC_AUTH_TOKEN` in the worker-env Secret
  outranks **both**.
- **Never pass `claude --bare`.** Bare mode does not read
  `CLAUDE_CODE_OAUTH_TOKEN` at all, so a bare run would ignore the token and
  fail auth with a perfectly good credential sitting on disk. agentloop does not
  pass it.
- **Rotation is the yearly chore.** The UI flags the token 30 days before its
  recorded expiry (not the session's 7 — rotating needs a browser, so the
  heads-up has to be long enough to schedule). Mint a replacement, which swaps
  the stored token, and let the old one lapse. The swap is atomic, so the worst
  case is in-flight runs failing auth once and resuming on the new token.
- **Where the recorded expiry came from is reported, because it is not always
  known.** The status carries an `expiresAtSource` of `cli`, `operator` or
  `estimated`:
  - `cli` — the mint flow read it off the CLI's own "valid for …" line, which
    the CLI computes from the credential it just minted. Rounded to whole days,
    so within ~12h of the truth. This is what minting on the daemon buys you
    when that line is present; the parse is written from the shipped
    renderer's source, and a wording it does not recognise falls through to
    `estimated` rather than guessing.
  - `operator` — you typed in the date Anthropic showed you.
  - `estimated` — nobody knows: mint-time plus a year, and labelled as a guess
    everywhere it is shown. A token that in fact lapses earlier gives **no**
    advance warning at all, so the fleet auth hold is the only ground truth in
    that case. This is what a paste with the expiry field left blank gets you.

**Which mode is in use is recorded on every run.** The `run outcome` log line
and its span carry `claudeCredentialMode`, one of `oauth`, `setup-token` or
`operator-env`, on success and failure alike — so a failing run's credential
provider is answerable from the logs after the fact:

```sh
clickhouse-client --host "$OTEL_CLICKHOUSE_HOST" --port "$OTEL_CLICKHOUSE_PORT" \
  --user "$OTEL_CLICKHOUSE_USER" --password "$OTEL_CLICKHOUSE_PASSWORD" \
  --database "$OTEL_CLICKHOUSE_DATABASE" --query \
  "SELECT LogAttributes['claudeCredentialMode'] AS mode, count()
   FROM otel_logs WHERE Body = 'run outcome'
     AND Timestamp > now() - INTERVAL 1 DAY GROUP BY mode"
```

The escalation copy follows the mode too: a fleet parked in setup-token mode is
told to rotate the token, not to run `claude auth login` — which would rewrite a
file the live token outranks, leaving the operator parked with no hint why.

### Multi-account caveat: verify the *intended* account

If the operator has more than one Claude login (e.g. a personal account
and a work account), it is easy to leave the wrong subscription signed in
on the Pod. The CLI gives no hint at runtime, so the wrong plan can be
silently used or billed until someone reads the credential files. Before
relying on a new deployment — and after any re-auth — run the inspection
one-liner above and confirm the email and subscription tier match the
account you mean to use.

### Routing through OpenRouter

The interactive Claude subscription login described above is one auth path;
the API-key path (see "Which mode to use") is the other, and it can be routed
through OpenRouter. [OpenRouter](https://openrouter.ai)
exposes an Anthropic-compatible and an OpenAI-compatible endpoint, so the
existing `claude` and `codex` agents work against it unchanged — only the
environment changes. The key lives in a `Secret`, not on the PVC, because
an API key is static (no refresh-in-place semantics like a Claude Max
OAuth token).

Create the Secret on the cluster:

```sh
kubectl -n agentloop create secret generic openrouter \
  --from-literal=ANTHROPIC_AUTH_TOKEN=sk-or-v1-...
# or, for the codex agent path:
kubectl -n agentloop create secret generic openrouter \
  --from-literal=OPENAI_API_KEY=sk-or-v1-...
```

Reference it on the **worker** Pod template (the per-issue Job that runs
`acpx`, not the leader Pod), adding the base URL as a plain env entry:

```yaml
env:
  - { name: ANTHROPIC_BASE_URL, value: "https://openrouter.ai/api" }   # the CLI appends /v1/messages
envFrom:
  - secretRef: { name: openrouter }
```

The dispatcher preserves the template's `env` and `envFrom` lists
(`internal/k8s/dispatcher.go`), so no agentloop change is required. Pick
the OpenRouter model slug via `promptArgs: [--model, <slug>]` in the
repo's `acpx-config`. The slug family must match the route
(`anthropic/...` for the claude path, `openai/...` etc. for the codex
path — the full catalogue lives at https://openrouter.ai/models). Model
fidelity for tool use varies, so stick to first-party Anthropic and
OpenAI slugs unless the repo is read-only. Set `account: openrouter` in
`acpx-config` so the per-comment footer makes the routing visible
without grepping logs.

The `home` PVC is still useful when the OpenRouter path coexists with a
Claude Max login (e.g. one repo on each), but it is not required by the
OpenRouter path on its own — the agent CLI reads the API key from env on
every run and never writes credential state to disk.

### Model proxy: the API key stays in the daemon

With an API key in `agentloop-worker-env`, the agent can read the key. The
model proxy (#1585) keeps it in the daemon instead:

```
worker ──Authorization: Bearer <Pod-bound RunStore token>──▶ daemon :8091
daemon: TokenReview + Pod lookup (same check as the RunStore)
        drop Authorization / x-api-key / Cookie, set x-api-key: <real key>
        ──▶ --model-proxy-upstream (streamed)
```

- **Daemon flags:** `--model-proxy-addr` (e.g. `0.0.0.0:8091`) and
  `--model-proxy-upstream`, both or neither. The upstream is the base URL
  without `/v1`: `https://api.anthropic.com`, or `https://openrouter.ai/api`
  (OpenRouter takes the key as `x-api-key` too, verified 2026-11-26). It must
  be `https`, with no user info, query or fragment, and must not end in `/v1`.
  The daemon checks this before anything else at startup.
- **The key:** `MODEL_PROXY_API_KEY` in `agentloop-secrets`, which only the
  leader loads. With the flags set and the key missing, the daemon refuses to
  start.
- **Endpoints:** only `POST /v1/messages`, `POST /v1/messages/count_tokens` and
  `GET /v1/models` are forwarded, in their plain spelling, without `Upgrade`.
  An authenticated caller asking for anything else gets a 404 and a WARN line
  `model proxy: refused endpoint` naming the path, so the key cannot reach the
  rest of the provider's API. An unauthenticated caller gets a 401 first.
- **Auth:** the caller's token is the worker's Pod-bound RunStore token (see
  "RunStore authentication"), sent as `Authorization: Bearer` (or
  `x-api-key`). The leader refuses a token whose Pod is deleted or has
  finished (Succeeded/Failed). A verdict is cached for a minute, so a token
  copied out of a Pod stops working at most a minute after its Pod finished or
  was deleted. When the token cannot be checked at all (TokenReview or the Pod
  lookup fails, e.g. the apiserver is briefly down), the proxy answers `503
  api_error` with `Retry-After: 5` and `x-should-retry: true`, which Claude
  Code retries, instead of a 401, which it reports as an auth failure. Nothing
  is cached then. The RunStore answers the same case with gRPC `Unavailable`
  instead of `Unauthenticated`; the worker's client retries every RPC on
  `Unavailable` up to five times (about 15 s at most). Both cover a short
  apiserver outage, not a long one. When the apiserver refuses the daemon
  itself (401/403: a lost `system:auth-delegator` binding or `get pods`
  permission), the daemon logs `daemon cannot check worker tokens` at ERROR;
  retrying does not fix that.
- **Errors:** an upstream 401/403 (the key was refused) or 402 (no credit)
  reaches the agent with its status but a body of the proxy's own, whose
  message starts with `agentloop model proxy: the provider refused
  MODEL_PROXY_API_KEY` or `… reports no credit for MODEL_PROXY_API_KEY`. The
  leader classifies runs on that text (see "Model-proxy hold" below). The
  provider's own message goes only to the daemon log (`model proxy: provider
  refused the key`, `providerMessage`). Every other response, including 429,
  5xx and streams, passes through unchanged, except that the proxy asks the
  provider for gzip itself and hands the body on decoded. Every upstream
  error is logged at WARN (`model proxy: upstream returned an error`) with the loop,
  issue and status.
- Like the RunStore, the proxy keeps serving while the daemon drains in-flight
  workers on shutdown.
- The `agentloop-runstore` Service needs a second port, `8091`, for workers to
  reach it.

**Which workers use it.** A worker uses the proxy when its environment has
`AGENTLOOP_MODEL_PROXY_URL`:

- `--model-proxy-worker-url` (e.g.
  `http://agentloop-runstore.agentloop.svc:8091`) gives it to **every**
  worker. The RunStore then also refuses `GetCredential` / `PutCredential`, so
  no worker can read the leader's Claude subscription credential. This is the
  SaaS setting.
- Without that flag (the proxy itself still needs `--model-proxy-addr` and
  `--model-proxy-upstream`), set `AGENTLOOP_MODEL_PROXY_URL` in a repo or
  issue `-env` Secret to move only that repo or issue to the proxy, e.g. to try it
  out next to a subscription fleet. Those workers skip the credential, but
  the RunStore still serves it to the others.

A worker on the proxy sets `ANTHROPIC_BASE_URL` to the proxy and
`ANTHROPIC_AUTH_TOKEN` to its Pod-bound token for the agent, and neither
restores nor saves the leader's credential blob, so it also gets no
`~/.claude.json` or `~/.claude/settings.json` (a headless API-key run needs
neither). It refuses to start (a preflight failure naming the cause) when:

- `ANTHROPIC_BASE_URL`, `ANTHROPIC_API_KEY`, `ANTHROPIC_AUTH_TOKEN`,
  `CLAUDE_CODE_OAUTH_TOKEN` or `CLAUDE_CODE_USE_BEDROCK` / `_VERTEX` /
  `_FOUNDRY` is also set in its environment or the prompt's acpx-config;
- the acpx-config routes to OpenRouter (point `--model-proxy-upstream` at
  OpenRouter instead);
- the acpx-config names any agent other than `claude`, also as a fallback:
  codex or gemini would run on a provider key of their own;
- `AGENTLOOP_MODEL_PROXY_URL` is not an absolute http(s) URL.

Known gap: a cloned repo's `.claude/settings.json` `env` block can still point
Claude Code elsewhere. That sends the Pod token, not the key, so nothing
leaks, but the proxy is bypassed for that run.

With OpenRouter as upstream, Claude Code sends Anthropic model ids, which
OpenRouter's `/api/v1/messages` accepts (verified 2026-11-26 for
`claude-haiku-4-5` and `claude-opus-4-6`). A full plan run on the default model
(`opus[1m]`) through OpenRouter succeeded in prod on 2026-11-27 (#1585).

**Model-proxy hold (#1591).** When the provider refuses the key or reports
no credit, every run fails the same way. With `--model-proxy-worker-url` set
(every worker on the proxy), the leader then parks the loop instead of
failing each issue:

- the issue goes back to its input label without using its restart budget;
- it gets one comment per key and kind ("the model provider refused
  MODEL_PROXY_API_KEY" / "… reports no credit …") with the fix, and the
  issue's state chip reads "🔑 paused — the model provider refused the
  daemon's API key" or "💳 paused — the model provider reports no credit";
- the daemon logs one `FLEET MODEL-PROXY HOLD ARMED` line and sends one
  notification;
- the run's `errorKind` is `model_proxy_auth` or `insufficient_credits`.

The hold releases when the key in the leader's environment changes, which
means `agentloop-secrets` changed and the leader restarted, or after the
30-minute backstop, when the next run tries again. A restart with the same
key, or reconnecting Claude, does not release it. The Claude subscription
auth hold is never armed on such a fleet, also not for a provider 401
without the marker.

A repo or issue that opted in through its `-env` Secret alone does not park
the loop (the other issues may still run on the subscription). Its run fails
with the classified `errorKind`, and it does not arm the Claude auth hold
either.

**Usage metering (#1585 step 4).** The proxy reads the token usage from
every successful `POST /v1/messages` response as it passes through: from the
`message_start` and `message_delta` events of a stream, or from `usage` in a
plain JSON answer. The numbers are what the provider reported, measured in the
daemon; a worker cannot change them, unlike the usage it reports about itself
in `output.json` and `run-stats.json`. They go to two places:

- `model-usage.json` in the run's directory, the run's totals and a split per
  model: requests, input, output, cache-read and cache-creation tokens (the
  latter also split into 5-minute and 1-hour cache writes, which are priced
  differently), and server-side web searches. Only the leader writes it, from
  one background writer, and the run database mirrors and restores it like the
  other run files. A ledger that cannot be read (cut short by a crash) is
  moved aside to `model-usage.json.corrupt-<time>` and a new one starts with
  `"reset": true`. A Pod dispatched before the leader recorded its run gets no
  ledger.
- the counters `agentloop_model_proxy_tokens_total{loop,model,kind}` (kind
  `input`, `output`, `cache_read`, `cache_creation`) and
  `agentloop_model_proxy_requests_total{loop,model,complete}`. Only Claude
  model ids (`claude-…`, `anthropic/claude-…`) become a `model` label, since
  the worker picks the model; any other is `other`. The ledger keeps the exact
  id.

Stream counts are cumulative, so the largest value of each count wins. When a
worker hangs up before the stream's end, the proxy keeps reading it for up to
5 seconds: `message_delta`, which carries the output count, follows the last
content at once, so hanging up early does not hide the output. For that the
proxy reads the request body before forwarding it (up to the API's 32 MB
limit; larger requests get 413). A response that still ends before its final
usage counts as `complete="false"` (`incompleteRequests` in the ledger): its
output tokens may be undercounted, since the provider bills what it
generated. Errors, `count_tokens` and `models` are not metered. Prices and
spend caps are not applied here yet; this is the base for both.

## Injecting secrets into workers

A worker (and therefore the agent running inside it) inherits its Pod's
environment, so any env var on the worker Pod is available to the agent. On
top of the template-level `env`/`envFrom` described above, the dispatcher
injects up to three **optional** Secrets on every worker container by naming
convention, giving you secret injection at three levels. Each level comes in
**two families**, one per delivery path: an `-env` Secret delivered as env vars,
and a `-files` Secret mounted as read-only files. A Secret has exactly one
delivery path, so a file-shaped credential never also leaks as an env var
(issue #1185).

| Level        | `-env` (env vars)                            | `-files` (files)                              | Scope                          |
| ------------ | -------------------------------------------- | --------------------------------------------- | ------------------------------ |
| Instance     | `agentloop-worker-env`                       | `agentloop-worker-files`                      | every worker in the namespace  |
| Per repo     | `agentloop-repo-<loop>-env`                  | `agentloop-repo-<loop>-files`                 | every issue of one loop (repo) |
| Per issue    | `agentloop-repo-<loop>-issue-<number>-env`   | `agentloop-repo-<loop>-issue-<number>-files`  | one issue                      |

`<loop>` is the loop name (`loop/REPO-NAME` → `REPO-NAME`) lowercased to a
valid Secret name (any character outside `[a-z0-9-]` becomes `-`). An `-env`
Secret's data keys become environment variables on the worker verbatim; a
`-files` Secret's keys become files under `/run/agentloop/secrets/<level>/`. See
[docs/worker-secrets.md](docs/worker-secrets.md) for which to use.

> **Breaking change.** The old single `agentloop-*-secrets` name (which injected
> the same Secret both as env vars and as files) is retired: dispatch now fails
> with a clear error if such a Secret still exists. Split each one into `-env`
> (its env-var keys) and/or `-files` (its file keys).

**No secret value is ever stored by AgentLoop** — not in the config DB, not
in the leader process. You create and own the Secrets out-of-band
(`kubectl`/GitOps); the dispatcher only *references* them by name. Every ref
is `optional`, so a Secret that does not exist is a plain no-op — you only
create the levels you need.

```sh
# Instance-wide: available to every worker (env vars).
kubectl -n agentloop create secret generic agentloop-worker-env \
  --from-literal=MY_SHARED_TOKEN=...

# Per repo: only workers of loop "acme" (env vars).
kubectl -n agentloop create secret generic agentloop-repo-acme-env \
  --from-literal=ACME_DEPLOY_KEY=...

# Per issue: only the worker for issue 42 of loop "acme" (env vars).
kubectl -n agentloop create secret generic agentloop-repo-acme-issue-42-env \
  --from-literal=ONE_OFF_TOKEN=...

# File-shaped credential for loop "acme": mounted read-only, never in the env.
kubectl -n agentloop create secret generic agentloop-repo-acme-files \
  --from-file=config=./kubeconfig   # lands at /run/agentloop/secrets/repo/config
```

**Precedence:** the refs are mounted instance → repo → issue, and Kubernetes
lets a later `envFrom` override an earlier one on a duplicate key, so the
most specific level wins — a var set in the per-issue Secret beats the same
var in the per-repo Secret, which beats the instance-wide one. Any explicit
`env` entry (including the template's own `env`) still overrides all three.

This reuses the same verbatim-passthrough machinery as the OpenRouter and
forge-token examples above (`internal/k8s/dispatcher.go`,
`internal/k8s/secrets.go`); the instance level in particular overlaps with
adding an `envFrom` to the worker template — the convention just lets you add
repo- and issue-scoped Secrets without editing the template.

**Live production observability (read-only).** The worker image bakes
`clickhouse-client` and `grpcurl`, so agents can query the production
observability stack directly — VictoriaMetrics (metrics), otelhouse ClickHouse
(logs + traces) and Parca (CPU profiles) — the same systems the weekly
`monitoring-report` reviews (issue #1132). Inject the endpoints and a
**read-only** credential on `agentloop-worker-env`:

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

See [docs/worker-secrets.md](docs/worker-secrets.md) for the full key table and
`AGENTS.md` for the query recipes. `OTEL_CLICKHOUSE_PASSWORD` is scrubbed from
agent output by `internal/redact`; the rest are credential-free endpoints.

## Operational notes

- **Replicas.** `daemon` must stay at one replica: it owns a `ReadWriteOnce`
  PVC and hosts the RunStore server, so use `strategy: Recreate` and never scale
  it beyond one.
- **Forge token lifecycle.** Rotate the token by updating the `Secret`; the
  next tick picks it up. The per-clone git credential helper resolves the
  token at push time, so no clone needs to be rewritten.
- **Backups.** The PVC holds the rate-limit history, per-issue locks and
  acpx session store. Back it up the same way you back up any other stateful
  PVC in your cluster.
- **Resource requests.** A single tick is cheap (seconds of Go); the
  per-issue agent is what consumes CPU/RAM. Size the worker template's
  requests against the agent — a Claude/Codex run can easily want a couple
  of GB. The leader Pod itself can stay small.
