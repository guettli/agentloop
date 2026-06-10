# Running agentloop in Kubernetes

agentloop is a Kubernetes-only Go binary: the long-running entrypoints
(`agentloop daemon` and `agentloop scheduler`) refuse to start outside a Pod.
Any Kubernetes distribution can host it: this guide uses
[k3s](https://k3s.io/) as the example because it installs with one command on
a single VM, but the same manifests work on GKE, AKS, EKS, Syself, OpenShift,
k0s, kind/minikube — anything that speaks the Kubernetes API.

## Pick the right workload type: `Deployment`, not `CronJob`

agentloop runs as a long-lived process. The leader uses a Lease-based leader
election so multiple replicas can run safely, and each "tick" dispatches the
per-issue agents as their own short-lived `batch/v1.Jobs`. A `CronJob` is the
wrong shape because the leader needs to stay up between ticks (it owns the
Lease, serves webhooks, and holds the in-memory tick channel).

Use a long-lived `Deployment` Pod instead: the Pod stays up between ticks, and
the per-issue worker Pods (created by `agentloop`'s built-in
`JobDispatcher`) inherit the right environment from the worker template
ConfigMap.

## What you need

| Object                  | Purpose                                                                   |
|---|---|
| Container image         | Holds the `agentloop` binary, `acpx` (from `pnpm-lock.yaml`) and any agent CLI it launches. |
| `PersistentVolumeClaim` | Backs `<loop-data>/` so per-issue meta, locks and the rate-limit state survive restarts (see README "Loop"). |
| `Secret`                | Holds `GITHUB_TOKEN` (or the equivalent forge token). The agent CLI's own credentials live on the PVC, **not** here — see "Agent authentication" below. |
| `git-sync` sidecar      | Pulls your deployment repo so the Pod sees the `loop/` config tree at a mounted path. `loop/` is meant to be git-tracked, so git-sync is the intended way to deliver it. |
| `Deployment`            | One replica running the tick loop. **Do not scale beyond 1**: the global lock is filesystem-local, and `ReadWriteOnce` volumes can only mount to one Pod anyway. |

## Building the image

The repo ships a Dockerfile at [`docker/Dockerfile`](docker/Dockerfile), and
CI publishes an **amd64-only** image to `ghcr.io/guettli/agentloop` on every
version bump, tagged both `:vMAJOR.MINOR.PATCH` and `:latest`. amd64-only
roughly halves the publish wall-clock and therefore the time until keel rolls
the Deployment (see "Auto-deploy with keel" below). If you need arm64, build
your own image from `docker/Dockerfile`. Use the published image directly (as
the manifests below do), or build your own:

```bash
docker build -f docker/Dockerfile -t agentloop:dev .
```

The Dockerfile is multi-stage:

1. **`frontend` stage** (`node:22-slim`, `--platform=$BUILDPLATFORM`):
   `pnpm install --frozen-lockfile` followed by
   `pnpm --filter agentloop-webui run build` produces the Vite output at
   `internal/webui/frontend/dist/`. Pinned to the build host's native arch
   so the JS toolchain never runs under QEMU emulation.
2. **`build` stage** (`golang:1.26`, `--platform=$BUILDPLATFORM`): cross-
   compiles the Go binary with `CGO_ENABLED=0 GOOS=$TARGETOS
   GOARCH=$TARGETARCH`. The SPA `dist/` from stage 1 is copied in before
   `go build` so the `//go:embed all:frontend/dist` directive in
   `internal/webui/server.go` picks up the freshly built assets.
3. **Runtime stage** (`node:22-slim`): installs `git`, `tini`, `pre-commit`
   and the pinned `acpx` from `pnpm-lock.yaml`. The compiled binary is
   copied to `/usr/local/bin/agentloop`.

`tini` is the image's PID 1 (signal forwarding and zombie reaping) — handy for
both the leader Pod and the per-issue worker Pods.

The agent CLI itself (Claude, Codex, Gemini, …) is launched by `acpx`; install
whichever one your `acpx-config` selects in the same image. The agent CLI
signs in with its own credentials, stored under `$HOME` on the PVC — see
"Agent authentication" below for where they live, how to inspect the active
account, and how to re-authenticate.

## Manifests (k3s example)

The manifests below use the `agentloop` namespace and assume `loop/` is
checked out from a git repository by a `git-sync` sidecar. Adjust paths and
image references for your environment.

```yaml
apiVersion: v1
kind: Namespace
metadata:
  name: agentloop
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: loop-data
  namespace: agentloop
spec:
  accessModes: [ReadWriteOnce]
  resources:
    requests:
      storage: 10Gi
  # k3s ships with the local-path provisioner as the default StorageClass.
  # On GKE/AKS/EKS/Syself omit storageClassName to use the cluster default,
  # or name your preferred class explicitly.
---
apiVersion: v1
kind: Secret
metadata:
  name: agentloop-secrets
  namespace: agentloop
type: Opaque
stringData:
  GITHUB_TOKEN: "ghp_replace_me"
  # For Codeberg / Forgejo repos:
  # GITEA_TOKEN: "your_codeberg_token"
  # Add other forge tokens as needed. The agent CLI's own credentials are
  # NOT stored here — they live on the loop-data PVC under $HOME
  # (see "Agent authentication" below).
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: agentloop
  namespace: agentloop
spec:
  replicas: 1                     # never scale up: the global lock is local.
  strategy:
    type: Recreate                # ReadWriteOnce volume → no rolling updates.
  selector:
    matchLabels:
      app: agentloop
  template:
    metadata:
      labels:
        app: agentloop
    spec:
      securityContext:
        runAsUser: 1000
        fsGroup: 1000
      containers:
        - name: agentloop
          image: ghcr.io/guettli/agentloop:latest
          envFrom:
            - secretRef:
                name: agentloop-secrets
          env:
            - name: HOME
              value: /home/agentloop
            - name: XDG_CACHE_HOME
              value: /data
          command: ["/bin/sh", "-c"]
          args:
            - |
              set -e
              # Wait for git-sync's initial clone before the first tick,
              # otherwise the first cycle no-ops and real work waits one
              # full sleep interval.
              until [ -e /loop/current ]; do sleep 1; done
              while true; do
                agentloop --loop-dir /loop --loop-data /data/agentloop || true
                sleep 300                # 5-minute tick
              done
          volumeMounts:
            - name: loop
              mountPath: /loop
              readOnly: true
            - name: data
              mountPath: /data
            - name: home
              mountPath: /home/agentloop
        - name: git-sync
          image: registry.k8s.io/git-sync/git-sync:v4.3.0
          args:
            - --repo=https://github.com/your-org/your-loop-config
            - --root=/loop
            - --period=60s
            - --link=current
          volumeMounts:
            - name: loop
              mountPath: /loop
      volumes:
        - name: loop
          emptyDir: {}
        - name: data
          persistentVolumeClaim:
            claimName: loop-data
        - name: home
          emptyDir: {}              # not durable across restarts — see note below
```

Two things to know about this manifest:

- **`HOME` and the acpx session store.** acpx keeps its persistent sessions
  under `~/.acpx/sessions/` (see README "Session"), and the agent CLI keeps
  its login credentials under `~/.claude/` (or the equivalent for other
  agents — see "Agent authentication" below). The example above puts `HOME`
  on an `emptyDir`, which means **both sessions and the agent login are
  lost** when the Pod restarts — fine for evaluation, **not** for production.
  For production, back `home` with its own `PersistentVolumeClaim` (or carve
  a `subPath` out of the `loop-data` PVC) so a crashed agent can be resumed
  from its real session in the next tick and so the agent login persists
  across rollouts.
- **`loop/` from `git-sync`.** The `git-sync` sidecar pulls your deployment
  repo every minute; agentloop reads the rendered tree at `/loop`. `loop/` is
  meant to be git-tracked, so git-sync is the intended way to deliver it.

## Quickstart on k3s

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

# 3. Edit the Secret in the manifest above, then apply it. k3s pulls
#    ghcr.io/guettli/agentloop:latest from the registry automatically.
kubectl apply -f agentloop.yaml

# 4. Watch the tick log.
kubectl -n agentloop logs -f deploy/agentloop
```

To run a locally built image instead of the published one, import it into
k3s's containerd and set the Deployment's `image:` to match:

```bash
docker build -f docker/Dockerfile -t agentloop:dev .
docker save agentloop:dev | sudo k3s ctr images import -
```

You should see one tick-summary line per cycle (see README "Tick summary").

## Highly available (multi-replica) mode

The single-replica Deployment above is the simplest configuration: one Pod
runs both the tick loop and every agent process. For HA — where you cannot
afford the gap between a node failure and the next reconcile tick — use
`agentloop scheduler` instead. It:

1. Joins a Lease-based leader election with its peer replicas
   (`coordination.k8s.io/v1.Lease`, named `agentloop` by default). Only the
   leader ticks; followers idle until the leader's Pod is replaced.
2. Dispatches each per-issue agent run as a `batch/v1.Job` ("worker Pod"),
   instead of forking acpx into its own process tree. The worker Pod mounts
   the same loop-data volume the leader does and writes
   `run-XXXX/output.json` into it; the leader's next tick reads the result.
3. Inherits the worker's `command:` and a few `AGENTLOOP_ISSUE_*` env vars
   from the scheduler, but everything else (image, securityContext, envFrom,
   volumes, imagePullSecrets, resource requests) comes verbatim from a
   `ConfigMap` template you ship alongside the Deployment.

A ready-to-apply manifest lives in
[`contrib/k8s/agentloop.yaml`](contrib/k8s/agentloop.yaml). Adjust the image
reference, the loop ConfigMap, the StorageClass on the PVC and the tokens in
the Secret, then `kubectl apply -f`.

### What you need that the single-replica setup did not

| Object | Why |
|---|---|
| `Role` + `RoleBinding` | The scheduler talks to the API server (Leases, Jobs, ConfigMaps). |
| `Lease` (created lazily) | Mutual exclusion across replicas; the leader holds the Lease. |
| `agentloop-job-template` `ConfigMap` | PodSpec used for every worker Job. |
| **RWX** `loop-data` PVC | Shared between scheduler replicas and every worker Job. RWO works only for the single-replica setup. |
| `PodDisruptionBudget(minAvailable: 1)` | Keep at least one candidate during voluntary disruptions. |
| `Secret` (`kubernetes.io/dockerconfigjson`), optional | Required only when the worker image is on a private registry — see "Private worker images" below. |

### Worker image

The worker image (`containers[0].image` in the `agentloop-job-template`
ConfigMap) must already contain the agent CLIs the run launches: `acpx`
(pinned by `pnpm-lock.yaml`) and whichever agent CLI `acpx` runs (Claude,
Codex, Gemini, …). The scheduler forks them inside the worker Pod, so they
need to be on its `PATH`.

The `agentloop` binary itself does **not** need to be baked into the worker
image. The PodSpec template ships an `inject-agentloop` init-container that
copies `agentloop` out of the scheduler image into a shared `emptyDir` mounted
in the worker container at `/agentloop-bin`. To make the worker actually run
that **injected** binary (rather than one baked into its own image), point the
scheduler at it with `--worker-binary /agentloop-bin/agentloop`; the dispatcher
then sets the worker's `command[0]` to that path. With the flag set, a custom
`workerImage` — to pin a specific `acpx` version, add tooling or shrink the
image — only needs to provide the CLIs.

If `--worker-binary` is left empty, the worker runs `agentloop` from the same
path the **leader** runs from (`os.Executable()`, e.g. `/usr/local/bin/agentloop`),
which only works when the worker image carries the binary at that path — as the
default `ghcr.io/guettli/agentloop:latest` image does. Custom worker images
should set `--worker-binary /agentloop-bin/agentloop` so the injected binary is
used regardless of the image.

### Auth handover

The leader does not pass tokens through Job env or args (anyone with
`get jobs` would then read them). Instead both leader and worker pull from
the same `Secret` via `envFrom`:

* `GITHUB_TOKEN` / `GITEA_TOKEN` / `FORGE_TOKEN` — in `agentloop-secrets`,
  referenced from the scheduler Deployment **and** from the worker PodSpec
  template. Rotating is one `kubectl apply`.
* Agent CLI credentials (Claude/Codex/Gemini config) — these live under
  `$HOME` on the shared `loop-data` PVC, not in a `Secret`. The worker
  PodSpec template mounts the same PVC and sets `HOME` to the same path the
  leader does, so the worker sees the same login the leader uses. See
  "Agent authentication" below for the full model — Claude in particular
  uses an OAuth token that the CLI refreshes in place and that a static
  `Secret` value cannot represent.

The agentloop binary itself acts as the git credential helper (see README
"Clone lifecycle"), so a worker Pod running the same image at the same path
resolves push credentials transparently.

### Private worker images

The default worker image (`ghcr.io/guettli/agentloop:latest`) is public, so a
plain `kubectl apply` works without registry credentials. A per-repo worker
image — set via `workerImage:` in `loop/<name>/config.yaml` or by replacing
`containers[0].image` in the `agentloop-job-template` ConfigMap — is often
private, in which case the kubelet returns `ImagePullBackOff` until a matching
pull secret is reachable from the worker Pod.

Create the registry secret once, with a PAT scoped to `read:packages` (ghcr.io)
or the registry's equivalent read-only role:

```bash
kubectl -n agentloop create secret docker-registry ghcr-pull \
  --docker-server=ghcr.io \
  --docker-username="$GHCR_USERNAME" \
  --docker-password="$GHCR_TOKEN"
```

Then attach it at one of two scopes:

* **Worker PodSpec only** (recommended). Add `imagePullSecrets` inside the
  PodSpec JSON in the `agentloop-job-template` ConfigMap so it covers only the
  worker Pods — the scheduler image stays unaffected:

  ```jsonc
  "serviceAccountName": "agentloop",
  "imagePullSecrets": [{ "name": "ghcr-pull" }],
  "containers": [ /* ... */ ]
  ```

  The dispatcher passes the PodSpec through verbatim (see
  `internal/k8s/dispatcher.go`), so the field is forwarded onto every Job it
  creates without further code changes.

* **ServiceAccount** (cluster-wide). Add `imagePullSecrets` to the `agentloop`
  ServiceAccount instead. Kubernetes then propagates the field onto every Pod
  the SA backs, which covers both the scheduler Deployment and the worker
  Jobs:

  ```yaml
  apiVersion: v1
  kind: ServiceAccount
  metadata:
    name: agentloop
    namespace: agentloop
  imagePullSecrets:
    - name: ghcr-pull
  ```

  Pick this scope when the scheduler image is also private — otherwise the
  PodSpec scope keeps the credential surface smaller.

The ready-to-apply manifest at
[`contrib/k8s/agentloop.yaml`](contrib/k8s/agentloop.yaml) carries both
attach points as commented-out fields; uncomment the one you want.

### Operational notes for HA mode

* **Replicas.** The recommended setup runs two replicas: a leader and a
  warm standby. The Lease's `LeaseDuration` (30 s by default) bounds how
  long the cluster can be without a leader after a node loss. Tune via
  `--lease-name` if you run multiple agentloop instances in one namespace.
* **Worker concurrency.** The leader still enforces every prompt's
  `concurrency:` ceiling, just by counting Jobs labelled
  `agentloop.io/loop=<name>` rather than by counting processes on a host.
  A prompt with `concurrency: 1` therefore caps to one worker Pod across
  the entire cluster.
* **Worker timeouts.** A Job inherits the prompt's `timeout` (Go duration)
  as its `activeDeadlineSeconds`, plus a 60 s margin so agentloop's own
  watchdog fires first.
* **Failed leader.** When the leader Pod dies mid-tick, the new leader
  reconciles on its first tick: it lists every running Job and treats any
  whose issue no longer carries the matching InProcessLabel as an orphan.
* **PVC backups.** Same as the single-replica setup — back up `loop-data/`
  as you would any stateful volume.

### Troubleshooting workers

The worker Pods that the scheduler dispatches are short-lived Jobs, so their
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
* **Agent runs but is unauthenticated.** The agent CLI reads its credentials
  from `$HOME` (e.g. `/data/home/.claude` for Claude). If the worker's `HOME`
  resolves to an empty `emptyDir` instead of the volume holding those
  credentials, the agent starts cleanly but acts as an anonymous user. Make
  sure the worker PodSpec template sets `HOME` to the mount path of the
  volume that carries the agent config, the same way the single-replica
  Deployment does (see "Auth handover" above). The "Inspecting which account
  is logged in" one-liner under "Agent authentication" below confirms which
  account the leader (and therefore every worker) is using.

## Other Kubernetes distributions

The manifest above is plain Kubernetes. Only two things differ between
distributions: the default `StorageClass` that backs the PVC, and how the
image reaches the cluster — the published `ghcr.io` image works anywhere with
registry egress, otherwise use your distribution's load command (e.g.
`k3s ctr images import`, `kind load docker-image`). Check your distribution's
docs for both.

## Optional: expose the web UI

`agentloop serve` is a separate sub-command (README "Web UI") that serves the
embedded Svelte SPA, the `/api/v1` JSON surface (including the published
`/api/v1/openapi.yaml` spec and the `/api/v1/docs` viewer), the WebAuthn
`/auth/*` endpoints, and the unauthenticated `/metrics` exposition. To run it
in the same cluster, add a second container to the Pod (or a second
`Deployment`) that runs `agentloop serve --addr 0.0.0.0:8080` against the
same `loop` and `loop-data` volumes, then put a `Service` and `Ingress` in
front of it with TLS terminated by your ingress controller. Set
`--rp-id` and `--origins` to the public hostname — WebAuthn refuses non-HTTPS
origins other than `localhost`.

The SPA assets are baked into the binary at build time (`//go:embed
all:frontend/dist`), so there is no extra volume to mount and no separate
Node runtime to keep alive — the same Pod image that runs the daemon also
serves the web surface. See `docs/api.md` for the API contract and token
auth scheme that external clients use against this endpoint.

## Webhooks in scheduler mode

Forge webhooks (README "Webhooks") wake the tick loop on the `daemon`
sub-command, which owns the HTTP server. The `scheduler` sub-command used in
this Kubernetes setup does *not* receive webhooks today — only the
leader-elected Pod owns the on-disk state, so a Service routing webhooks to
any replica is not currently safe. Until that is wired, drop the default
`--interval=1h` back down to `--interval=5m` if you need the historical
"tick every 5 minutes" responsiveness in-cluster.

## Auto-deploy with keel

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
the cluster. It honours the Deployment's update strategy, so `Recreate`
(required because `loop-data` is `ReadWriteOnce`) keeps the old Pod from
holding the PVC while the new one starts.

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

## Agent authentication

agentloop and the agent CLI authenticate independently and store their
credentials in different places. Mixing the two up is the most common source
of confusion when an operator asks "which Claude account is this Pod
actually using?".

| Subject              | Credential                            | Where it lives                              |
|---|---|---|
| agentloop → forge    | `GITHUB_TOKEN` / `GITEA_TOKEN` / …    | `agentloop-secrets` `Secret` (env var)      |
| agent CLI → provider | OAuth token (Claude Max), API key, … | A file under `$HOME` on the `loop-data` PVC |

The rest of this section focuses on the **agent** half. For the forge half,
see README "Running" (agentloop reuses the forge CLI's own resolution).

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

acpx's persistent session store (`$HOME/.acpx/sessions/`, see README
"Session") sits under `$HOME` on the same PVC, so a re-auth and any
in-flight agent sessions survive Pod restarts together.

**This requires `$HOME` to be on persistent storage.** The example manifest
above puts `home` on an `emptyDir` and is therefore evaluation-only — back
`home` with its own PVC (or a `subPath` of `loop-data`) before relying on
the deployment. The production deployment maintained by this repo's authors
mounts `$HOME=/data/home` directly from the `loop-data` PVC. In scheduler
mode the same path must be set on the worker PodSpec template so every
worker Pod sees the same login (see "Auth handover" above).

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
billed against the signed-in account, and the CLI itself does not surface
which one is which. In scheduler mode the leader Pod and the worker Pods
mount the same PVC, so the leader's credential file is the authoritative
source — checking it on the leader Pod answers the question for every
worker Job it will dispatch.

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

The login flow writes a fresh `.credentials.json` to `$HOME/.claude/`. As
long as `$HOME` is on the PVC, the file survives the next Pod restart and
the next agentloop tick (or the next worker Job in scheduler mode) picks
the new credential up — no Deployment rollout required. (For non-Claude
agents, substitute the equivalent login command from that CLI; the same
"interactive login writes a file under `$HOME`" shape applies.)

### Multi-account caveat: verify the *intended* account

If the operator has more than one Claude login (e.g. a personal account
and a work account), it is easy to leave the wrong subscription signed in
on the Pod. The CLI gives no hint at runtime, so the wrong plan can be
silently used or billed until someone reads the credential files. Before
relying on a new deployment — and after any re-auth — run the inspection
one-liner above and confirm the email and subscription tier match the
account you mean to use.

### Routing through OpenRouter

The interactive Claude Max login described above is one auth path; an
API-key path is the alternative. [OpenRouter](https://openrouter.ai)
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
  - { name: ANTHROPIC_BASE_URL, value: "https://openrouter.ai/api/v1" }
envFrom:
  - secretRef: { name: openrouter }
```

The dispatcher preserves the template's `env` and `envFrom` lists
(`internal/k8s/dispatcher.go`), so no agentloop change is required. Pick
the OpenRouter model slug via `promptArgs: [--model, <slug>]` in the
loop's `acpx-config`; see [README § Routing through OpenRouter](README.md#routing-through-openrouter)
for the agent-specific recipes and the slug-family caveat. Set
`account: openrouter` in `acpx-config` so the per-comment footer makes
the routing visible without grepping logs.

The `home` PVC is still useful when the OpenRouter path coexists with a
Claude Max login (e.g. one loop on each), but it is not required by the
OpenRouter path on its own — the agent CLI reads the API key from env on
every run and never writes credential state to disk.

## Operational notes

- **Replicas.** Each replica joins a Lease-based leader election, so it is
  safe to scale beyond one. Only the leader runs ticks; non-leaders idle
  waiting for the Lease.
- **Forge token lifecycle.** Rotate the token by updating the `Secret`; the
  next tick picks it up. The per-clone git credential helper resolves the
  token at push time (see README "Clone lifecycle"), so no clone needs to be
  rewritten.
- **Backups.** The PVC holds the rate-limit history, per-issue locks and
  acpx session store. Back it up the same way you back up any other stateful
  PVC in your cluster.
- **Resource requests.** A single tick is cheap (seconds of Go); the
  per-issue agent is what consumes CPU/RAM. Size the worker template's
  requests against the agent — a Claude/Codex run can easily want a couple
  of GB. The leader Pod itself can stay small.
