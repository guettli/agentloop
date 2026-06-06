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
| `ConfigMap` or git-sync | Provides the `loop/` config tree. Mount a `ConfigMap` for a tiny config, or run a `git-sync` sidecar that pulls your deployment repo (the recommended pattern — `loop/` is meant to be git-tracked). |
| `Deployment`            | One replica running the tick loop. **Do not scale beyond 1**: the global lock is filesystem-local, and `ReadWriteOnce` volumes can only mount to one Pod anyway. |

## Building the image

There is no shipped Dockerfile yet; a minimal one looks like this (place it
next to the repo, build with `docker build -t agentloop:dev .`):

```dockerfile
# Build stage
FROM golang:1.23 AS build
WORKDIR /src
COPY . .
RUN go build -o /out/agentloop .

# Runtime stage
FROM node:22-slim
RUN apt-get update && apt-get install -y --no-install-recommends \
        git ca-certificates tini && rm -rf /var/lib/apt/lists/*
WORKDIR /agentloop
COPY package.json pnpm-lock.yaml ./
RUN corepack enable && pnpm install --frozen-lockfile
COPY --from=build /out/agentloop /usr/local/bin/agentloop
ENV PATH=/agentloop/node_modules/.bin:$PATH
ENTRYPOINT ["/usr/bin/tini", "--"]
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
  # Add forge tokens / agent credentials as needed.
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
    matchLabels: { app: agentloop }
  template:
    metadata:
      labels: { app: agentloop }
    spec:
      securityContext:
        runAsUser: 1000
        fsGroup: 1000
      containers:
        - name: agentloop
          image: agentloop:dev
          envFrom:
            - secretRef: { name: agentloop-secrets }
          env:
            - name: HOME
              value: /home/agentloop
            - name: XDG_CACHE_HOME
              value: /data
          command: ["/bin/sh", "-c"]
          args:
            - |
              set -e
              while true; do
                agentloop --loop /loop --loop-data /data/agentloop || true
                sleep 300                # 5-minute tick
              done
          volumeMounts:
            - { name: loop,   mountPath: /loop, readOnly: true }
            - { name: data,   mountPath: /data }
            - { name: home,   mountPath: /home/agentloop }
        - name: git-sync
          image: registry.k8s.io/git-sync/git-sync:v4.3.0
          args:
            - --repo=https://github.com/your-org/your-loop-config
            - --root=/loop
            - --period=60s
            - --link=current
          volumeMounts:
            - { name: loop, mountPath: /loop }
      volumes:
        - name: loop
          emptyDir: {}
        - name: data
          persistentVolumeClaim: { claimName: loop-data }
        - name: home
          emptyDir: {}              # holds ~/.acpx/sessions/ across restarts? See note.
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
  repo every minute; agentloop reads the rendered tree at `/loop`. For a
  smaller setup (a handful of files), replace the sidecar with a `ConfigMap`
  mount — but remember to re-deploy when you edit a prompt.

## Quickstart on k3s

```bash
# 1. Install k3s on a Linux VM (use --write-kubeconfig-mode 644 so kubectl works as your user).
curl -sfL https://get.k3s.io | sh -s - --write-kubeconfig-mode 644
export KUBECONFIG=/etc/rancher/k3s/k3s.yaml

# 2. Build and import the image (k3s ships with containerd, not docker).
docker build -t agentloop:dev .
docker save agentloop:dev | sudo k3s ctr images import -

# 3. Edit the Secret in the manifest above, then apply it.
kubectl apply -f agentloop.yaml

# 4. Watch the tick log.
kubectl -n agentloop logs -f deploy/agentloop
```

You should see one tick-summary line per cycle (see README "Tick summary").

## Other Kubernetes distributions

The manifest above is plain Kubernetes; only the StorageClass and image-load
step differ between distributions:

| Distribution             | Notes                                                                                  |
|---|---|
| **k3s** (this guide)     | Default StorageClass is `local-path`. Import images with `k3s ctr images import`.       |
| **GKE** (Google Cloud)   | Default StorageClass is `standard-rwo` (regional persistent disk). Push to Artifact Registry. |
| **AKS** (Azure)          | Default StorageClass is `managed-csi`. Push to ACR.                                     |
| **EKS** (AWS)            | Install the EBS CSI driver, then use `gp3`. Push to ECR.                                |
| **Syself** (Hetzner)     | Hetzner CSI driver provides the default StorageClass. Push to any OCI registry the cluster can reach. |
| **kind / minikube**      | Use the cluster's image-load command (`kind load docker-image`, `minikube image load`). |

Nothing in agentloop talks to a cloud provider directly — it only needs a
mountable volume for `<loop-data>/`, network egress to your forge, and the
forge token in `GITHUB_TOKEN` (or equivalent).

## Optional: expose the web UI

`agentloop serve` is a separate sub-command (README "Web UI"). To run it in
the same cluster, add a second container to the Pod (or a second
`Deployment`) that runs `agentloop serve --addr 0.0.0.0:8080` against the
same `loop` and `loop-data` volumes, then put a `Service` and `Ingress` in
front of it with TLS terminated by your ingress controller. Set
`--rp-id` and `--origins` to the public hostname — WebAuthn refuses non-HTTPS
origins other than `localhost`.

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
