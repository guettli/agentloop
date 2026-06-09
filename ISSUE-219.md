## Goal

Make private worker images (e.g. `ghcr.io/guettli/sharedinbox-dev`) a first-class supported case in agentloop's HA / scheduler mode. The dispatcher already passes the operator's PodSpec through verbatim (`internal/k8s/dispatcher.go:38-44`, `internal/k8s/dispatcher.go:218-222`), so `imagePullSecrets` can already be set today — but nothing tells the operator that, and there is no preflight to catch the broken case. Fix the documentation gap, ship a commented example, and add a reusable check function so the upcoming `agentloop preflight` subcommand can call it.

## Non-goals

- Not adding a `--worker-image-pull-secret` CLI flag. The dispatcher is template-driven by design (`internal/k8s/dispatcher.go:38-44`); a flag would split the source of truth.
- Not implementing the `agentloop preflight` subcommand itself — that is the separate "preflight issue" referenced in #219. We only ship the check function it will call.
- Not creating the registry Secret automatically. Operators run `kubectl create secret docker-registry` themselves; we document it.

## Concrete changes

### 1. `contrib/k8s/agentloop.yaml` — example wiring

Edit the worker PodSpec template ConfigMap (currently `contrib/k8s/agentloop.yaml:104-141`) to show both supported paths as commented-out lines the operator uncomments:

- Inside `pod-spec.json`, after `"serviceAccountName": "agentloop"`, add a commented `"imagePullSecrets": [ { "name": "ghcr-pull" } ]` field.
- On the `agentloop` ServiceAccount (lines 24–28), add a commented `imagePullSecrets:` block as the alternative attach point.

Keep them commented so a default `kubectl apply -f` on a public image still works.

### 2. `KUBERNETES.md` — new "Private worker images" subsection

Add a subsection under "Highly available (multi-replica) mode" (just before "### Operational notes for HA mode", around `KUBERNETES.md:259`). Contents:

- Why this is needed (the public `ghcr.io/guettli/agentloop` works without auth; a per-repo private image does not).
- The two supported attach points (PodSpec `imagePullSecrets`, ServiceAccount `imagePullSecrets`) — recommend the PodSpec path because it keeps the worker-vs-leader image-pull config visible in one ConfigMap.
- Copy-pasteable `kubectl create secret docker-registry ghcr-pull --docker-server=ghcr.io --docker-username=… --docker-password=$GHCR_TOKEN --namespace=agentloop` block, with a note about the required `read:packages` scope on the PAT.
- A pointer to the uncomment-this line in `contrib/k8s/agentloop.yaml`.

Also update the table at `KUBERNETES.md:232-240` ("What you need that the single-replica setup did not") to add a `Secret (docker-registry, optional)` row.

### 3. `internal/k8s/preflight.go` — new file with the pull-secret check

Reusable check that the (future) `agentloop preflight` subcommand will call. Signature roughly:

```go
// CheckWorkerImagePullSecret returns nil if the worker PodSpec's
// container[0].image either lives in a public registry or has a matching
// imagePullSecret resolvable in the worker namespace.
func CheckWorkerImagePullSecret(ctx context.Context, c *Client, namespace string, spec PodSpec) error
```

Logic:

1. Parse `containers[0].image` from the template (reuse `loadJobTemplate` / `PodSpec` types from `internal/k8s/dispatcher.go:88-108`).
2. Treat a registry host as "needs auth" if it is anything other than the well-known public default (`docker.io`) — explicitly include `ghcr.io`, `quay.io`, `*.pkg.dev`, `*.amazonaws.com`, plus any host segment containing a `.` other than `docker.io`. Err on the side of warning; false positives cost the user a one-line override.
3. Collect `imagePullSecrets` from:
   - The PodSpec template (`spec["imagePullSecrets"]`).
   - The referenced ServiceAccount (default `agentloop`) — `GET /api/v1/namespaces/<ns>/serviceaccounts/<name>`.
4. For each named Secret, `GET /api/v1/namespaces/<ns>/secrets/<name>` and verify:
   - It exists.
   - `type == kubernetes.io/dockerconfigjson` (or `kubernetes.io/dockercfg`).
   - The decoded `.dockerconfigjson` has an `auths` entry whose host matches the image's registry host.
5. Return a typed error (`ErrMissingPullSecret`, `ErrUnreadablePullSecret`, `ErrPullSecretHostMismatch`) so the eventual preflight subcommand can format actionable output.

No subcommand wiring in this PR — just the function + tests, exposed for the preflight issue to import.

### 4. `internal/k8s/preflight_test.go` — unit tests

Table-driven cases against a fake `*Client` (the existing test helpers in `internal/k8s/k8s_test.go` already stub `client.do`):

- Public image (`docker.io/library/alpine`) → no error, regardless of secrets.
- `ghcr.io/...` with matching `dockerconfigjson` in PodSpec → ok.
- `ghcr.io/...` with matching secret on the ServiceAccount → ok.
- `ghcr.io/...` with no secrets → `ErrMissingPullSecret`.
- `ghcr.io/...` with a secret whose `auths` map only has `quay.io` → `ErrPullSecretHostMismatch`.
- Secret referenced but missing in the namespace → `ErrUnreadablePullSecret`.

### 5. `internal/k8s/dispatcher_test.go` — regression test

Add one case to whatever test covers `overlayWorkerCommand` (`internal/k8s/dispatcher.go:223-266`) to assert that a template carrying `imagePullSecrets` round-trips through `deepCopyPodSpec` and ends up in the final Job's PodSpec unchanged. Cheap insurance that a future refactor of `overlayWorkerCommand` does not silently drop the field.

## Files touched

- `contrib/k8s/agentloop.yaml` (edit)
- `KUBERNETES.md` (edit)
- `internal/k8s/preflight.go` (new)
- `internal/k8s/preflight_test.go` (new)
- `internal/k8s/dispatcher_test.go` (edit — add one subtest)

## Out of scope / follow-ups

- The `agentloop preflight` subcommand that wires up `CheckWorkerImagePullSecret` — tracked in the separate preflight issue referenced in #219.
- Detecting wrong-architecture images (a different ImagePullBackOff cause). Belongs to the same preflight follow-up.
- Auto-rotating ghcr PATs. Out of scope for agentloop.
