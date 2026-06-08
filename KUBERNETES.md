# Running agentloop in Kubernetes

agentloop is a small Go binary that is invoked periodically (one "tick" per
invocation — see README.md). Any Kubernetes distribution can host it: this
guide uses [k3s](https://k3s.io/) as the example because it installs with one
command on a single VM, but the same manifests work on GKE, AKS, EKS, Syself,
OpenShift, k0s, kind/minikube — anything that speaks the Kubernetes API.

## Pick the right workload type: `Deployment`, not `CronJob`

The obvious mapping ("agentloop runs from cron" → "use a `CronJob`") is
**wrong**. A `CronJob` Pod terminates when its main process exits, and that
kills every subprocess the Pod's PID 1 spawned — including the detached `acpx`
agent processes agentloop relies on. The detached-agent design (see README
"Loop" and "Locking and crash recovery") assumes the agent survives the tick
that started it.

Use a long-lived `Deployment` Pod with an internal scheduling loop instead:
the Pod stays up between ticks, so a running agent is just another process
inside it. agentloop's global lock (`<loop-data>/agentloop.lock`) prevents
overlapping ticks even when the inner loop fires faster than a tick takes.

## What you need

| Object                  | Purpose                                                                   |
|---|---|
| Container image         | Holds the `agentloop` binary, `acpx` (from `pnpm-lock.yaml`) and any agent CLI it launches. |
| `PersistentVolumeClaim` | Backs `<loop-data>/` so per-issue meta, locks and the rate-limit state survive restarts (see README "Loop"). |
| `Secret`                | Holds `GITHUB_TOKEN` (or the equivalent forge token) and any agent credentials. |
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

`tini` reaps zombie children, which matters because agentloop spawns detached
`acpx` processes whose parent (agentloop) exits between ticks.

The agent CLI itself (Claude, Codex, Gemini, …) is launched by `acpx`; install
whichever one your `acpx-config` selects in the same image, or mount its
credentials in via a `Secret`.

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
  # Add other forge tokens / agent credentials as needed.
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
  under `~/.acpx/sessions/` (see README "Session"). The example above puts
  `HOME` on an `emptyDir`, which means sessions are lost when the Pod
  restarts — fine for evaluation, **not** for production. For production,
  back `home` with its own `PersistentVolumeClaim` (or carve a subPath out of
  the `loop-data` PVC) so a crashed agent can be resumed from its real
  session in the next tick.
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
* Agent CLI credentials (Claude/Codex/Gemini config) — mount a Secret at
  `/home/agentloop/.config/<agent>` in the worker PodSpec template the same
  way; acpx picks them up at startup.

The agentloop binary itself acts as the git credential helper (see README
"Clone lifecycle"), so a worker Pod running the same image at the same path
resolves push credentials transparently.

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
  whose issue no longer carries the matching InProcessLabel as an orphan
  (today's behaviour, just driven by Job listings rather than `/proc`).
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
  Deployment does (see "Auth handover" above).

## Per-repo worker environments

By default every worker Pod runs the single image set in the
`agentloop-job-template` ConfigMap (`container[0].image`). Two opt-in,
per-loop settings let each repo run in its own environment instead. Both are
ignored outside Kubernetes.

### `workerImage`: a fixed per-loop image

Set `workerImage` in `loop/REPO-NAME/config.yaml` to override the worker image
for that loop only:

```yaml
# loop/acme/config.yaml
repoURL: https://github.com/acme/acme
usernames: [alice]
workerImage: ghcr.io/acme/acme-dev:latest
```

Omitting it keeps the template's image (the cluster-wide default), so existing
loops are unchanged. The image must carry the agent CLIs (`acpx`, and whatever
`acpx` launches); the `agentloop` binary itself is injected by the
`inject-agentloop` init-container and need not be baked in.

### `devcontainer: true`: build the worker from `.devcontainer/devcontainer.json`

Set `devcontainer: true` to build the worker Pod from the repo's own
`.devcontainer/devcontainer.json`, using
[`coder/envbuilder`](https://github.com/coder/envbuilder). envbuilder reads the
devcontainer, builds it **in-cluster, daemonless** (kaniko-style, no privileged
Docker) into the Pod's root filesystem, then runs the agentloop worker inside
the result. The `JobDispatcher` / Job lifecycle is unchanged — Kubernetes still
owns the timeout, TTL reaping, and crash-as-failure.

```yaml
# loop/acme/config.yaml
repoURL: https://github.com/acme/acme
usernames: [alice]
devcontainer: true
# Optional: image envbuilder falls back to when the repo has no
# .devcontainer/ (workerImage doubles as ENVBUILDER_FALLBACK_IMAGE here):
workerImage: ghcr.io/guettli/agentloop:latest
```

Make a repo's devcontainer agentloop-ready by adding the
[`agentloop` devcontainer Feature](../contrib/devcontainer-feature/src/agentloop)
(installs `acpx` + helpers) to its `.devcontainer/devcontainer.json`:

```jsonc
{
  "image": "mcr.microsoft.com/devcontainers/base:debian",
  "features": {
    "ghcr.io/devcontainers/features/node:1": {},
    "ghcr.io/guettli/agentloop/agentloop:0": {}
  }
}
```

**Operator requirements** (all verified end-to-end on a live cluster):

* **`HOME` must point at the agent credentials on the PVC.** envbuilder
  overrides `HOME` to the build user's home (e.g. `/home/node`). agentloop
  re-exports the `HOME` value from the template's worker env before launching
  the agent, so set the template's `HOME` to where Claude's credentials live
  (the data PVC, e.g. `/data/home`), **not** an ephemeral `emptyDir`. Otherwise
  the agent starts unauthenticated. Other env (`XDG_CACHE_HOME`, Secret
  `envFrom`) passes through unchanged.
* **Private base images need envbuilder-level registry credentials.**
  envbuilder pulls the devcontainer base image *itself* (not via the kubelet's
  `imagePullSecrets`), so a private base fails with `UNAUTHORIZED`. Provide
  `ENVBUILDER_DOCKER_CONFIG_BASE64` (a base64 `~/.docker/config.json`) in the
  worker env, or use a public base. Public images need nothing.
* **glibc base images.** The injected `agentloop` binary is glibc-built, so the
  base image must be glibc (debian/ubuntu). Alpine/musl bases run the agent
  toolchain but not the injected binary.
* **Build time.** The first run on a repo builds the image inside the Pod;
  agentloop adds a build margin to the Job's `activeDeadlineSeconds` so build
  time is not charged against the agent's own timeout. A registry
  `ENVBUILDER_CACHE_REPO` makes subsequent builds fast.

envbuilder builds as root (the worker container's `securityContext` is forced to
`runAsUser: 0`) and then drops the agent to the devcontainer image's user, so the
agent runs unprivileged with PVC files owned by that user via `fsGroup`.

## Other Kubernetes distributions

The manifest above is plain Kubernetes. Only two things differ between
distributions: the default `StorageClass` that backs the PVC, and how the
image reaches the cluster — the published `ghcr.io` image works anywhere with
registry egress, otherwise use your distribution's load command (e.g.
`k3s ctr images import`, `kind load docker-image`). Check your distribution's
docs for both.

## Optional: expose the web UI

`agentloop serve` is a separate sub-command (README "Web UI"). To run it in
the same cluster, add a second container to the Pod (or a second
`Deployment`) that runs `agentloop serve --addr 0.0.0.0:8080` against the
same `loop` and `loop-data` volumes, then put a `Service` and `Ingress` in
front of it with TLS terminated by your ingress controller. Set
`--rp-id` and `--origins` to the public hostname — WebAuthn refuses non-HTTPS
origins other than `localhost`.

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

After CI finishes a version bump, watch the new Pod come up and confirm its
running image digest matches the freshly built `:latest`:

```bash
kubectl -n agentloop get pod -l app=agentloop -w
kubectl -n agentloop get pod -l app=agentloop \
  -o jsonpath='{.items[0].status.containerStatuses[?(@.name=="agentloop")].imageID}'
```

With `@every 1m` polling, keel typically rolls within a minute of the digest
appearing in GHCR.

## Operational notes

- **One replica only.** The global lock is a file on disk; running two
  replicas means two agentloop processes racing on the same volume.
  `replicas: 1` + `strategy: Recreate` is the only correct configuration.
- **Forge token lifecycle.** Rotate the token by updating the `Secret`; the
  next tick picks it up. The per-clone git credential helper resolves the
  token at push time (see README "Clone lifecycle"), so no clone needs to be
  rewritten.
- **Backups.** The PVC holds the rate-limit history, per-issue locks and
  acpx session store. Back it up the same way you back up any other stateful
  PVC in your cluster.
- **Resource requests.** A single tick is cheap (seconds of Go); the
  detached agent is what consumes CPU/RAM. Size requests against the
  agent, not agentloop itself — a Claude/Codex run can easily want a couple
  of GB.
