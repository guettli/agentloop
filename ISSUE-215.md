## Goal

Add an `agentloop preflight` check (and run it at `scheduler` startup) that validates each loop's worker `Job` template against the live cluster. The checks fail fast with a clear, actionable message instead of silently dispatching workers that can never start — the exact class of breakage that hid issue #203 for hours.

## What to validate

The dispatcher reads a `PodSpec` from a ConfigMap key (`agentloop-job-template` → `pod-spec.json`) and overlays the worker command (see `internal/k8s/dispatcher.go:88` and `internal/k8s/dispatcher.go:223`). Preflight walks that same template plus the loop config and checks:

1. **Template ConfigMap exists and is well-formed.** The ConfigMap named by `--job-template` exists in the scheduler's namespace; the `pod-spec.json` key is present; it unmarshals; it has at least one container. (Today `schedulerDispatcherFactory` in `scheduler.go:171` only probes existence — extend it.)
2. **Every referenced ConfigMap/Secret resolves.** Walk `volumes[]` for `configMap.name`, `secret.secretName`, `projected.sources[*].{configMap,secret}`, and walk each container's `envFrom[]` (`configMapRef`/`secretRef`) and `env[*].valueFrom.{configMapKeyRef,secretKeyRef}`. For each: `GET /api/v1/namespaces/<ns>/configmaps/<name>` or `…/secrets/<name>`. A 404 fails unless the reference is marked `optional: true`. This is the check that would have flagged the missing `agentloop-loop` ConfigMap from #203.
3. **Image / pull-secret coherence.** For each container image:
   - If the registry host is in a small allowlist of public registries (`docker.io`, `ghcr.io`, `quay.io`, `registry.k8s.io`, `gcr.io`, `public.ecr.aws`), no pull secret is required.
   - Otherwise require at least one `imagePullSecrets[]` entry **and** verify each named Secret exists and has type `kubernetes.io/dockerconfigjson` or `kubernetes.io/dockercfg`.
   - This is a declarative check; an optional `--preflight-probe` (see below) does the real pull.
4. **Agentloop binary path.** The dispatcher overlays `command: [d.AgentloopBinary]` (`dispatcher.go:242`). Preflight cross-checks the configured `--agentloop-binary` (defaults to the current `os.Executable()`, resolved by `schedulerDispatcherFactory`) against the worker container:
   - If the template declares an `initContainers[*]` with name `inject-agentloop` (a documented convention we add — operators can use it to copy the leader's binary into an `emptyDir` shared with the worker), require its `volumeMounts` to expose a `mountPath` that is the parent of `--agentloop-binary`, and require the worker container to mount the same volume at the same parent.
   - If no init container is declared, this check is skipped with a note ("binary assumed baked into image; preflight cannot verify without `--preflight-probe`").
5. **HOME points at a populated path.** Look up the worker container's `HOME` env value (default `/root` if absent). Resolve which volumeMount serves that path; reject configurations where `HOME` resolves to a fresh `emptyDir` with no `initContainers` writing credentials into it AND no Secret-derived mount underneath. Acceptable shapes: HOME is on a Secret/projected mount; HOME is on a PVC (assumed pre-seeded); HOME is on an emptyDir but an init container or env-from Secret seeds `.claude.json` / `.config/anthropic` / `GEMINI_API_KEY`. The leader knows whether `agent.LoadConfig` will need Claude or Codex via the loop's `acpx-config`, so tailor the expected credential filename to the chosen agent.
6. **Acpx-config staging path is writable.** The fix in #210 (`a0f5a00` / `ad9da01`) writes `acpx-config` next to the prompt via `agent.WriteConfig`. Confirm the volume backing `spec.PromptPath`'s directory in the worker matches the one backing it in the leader (both must mount the same PVC by claim name). A mismatch here is what made the original #203 worker silently look in the wrong directory.

## Implementation

### New package: `internal/k8s/preflight`

- `preflight.go` exports:
  ```go
  type Report struct {
      Checks []Check       // one entry per validation rule
  }
  type Check struct {
      Name    string       // "configmap-volume:loop", "image-pull-secret", ...
      Loop    string       // which loop's template
      Status  Status       // OK | Warn | Fail
      Message string       // human-readable; includes the resource name
      Detail  string       // multi-line; printed under -v
  }
  func (r Report) HasFailures() bool
  func (r Report) Print(w io.Writer)
  
  type Options struct {
      Namespace     string
      LoopName      string
      Template      k8s.PodSpec   // already-unmarshalled pod-spec.json
      AgentloopBin  string        // from --agentloop-binary / os.Executable
      Acpx          agent.Config  // to tailor credential-file expectations
      Probe         bool          // launches the probe Job (see below)
      ProbeTimeout  time.Duration
  }
  func Run(ctx context.Context, client *k8s.Client, opts Options) (Report, error)
  ```
- One function per check (`checkConfigMapVolumes`, `checkSecretVolumes`, `checkImagePull`, `checkBinaryPath`, `checkHome`, `checkAcpxConfigPath`). Each returns `[]Check`; `Run` concatenates and returns the `Report`.
- Reuses `Client.Get` (already exported in `k8s.go:151`). No new RBAC verbs needed beyond what the manifest grants — `configmaps` and `secrets` (we already have `configmaps` get/list; preflight needs `secrets` get → add to `contrib/k8s/agentloop.yaml`).

### Optional active probe (`--preflight-probe`)

Off by default (it costs a Job and ~20-60s). When on, preflight launches one short-lived worker Job per loop with `command: [<agentloop-binary>, preflight, --probe-inside]` and `activeDeadlineSeconds: 60`. The `--probe-inside` mode runs inside the worker Pod and:

- Reports the actual `os.Executable()` resolved path (catches binary-path mismatches the init-container check can't see).
- Stats `$HOME` and `$HOME/.claude.json` (or whichever credential file the agent needs).
- Checks the staged prompt directory is writable.
- Writes a small JSON result to stdout that the leader reads via `Pods/log` (we already have RBAC for `pods/log`).

The leader polls the Job; if it ends with `Failed` (ImagePullBackoff → `imagePull.message` is captured from the Pod's `status.containerStatuses[*].state.waiting.reason`), the report explains exactly which step failed. This is what gives the "caught in seconds, not hours" guarantee for the image-pull case.

### CLI subcommand: `agentloop preflight`

New `preflight.go` at repo root, registered in `main.go:78`:

```go
func newPreflightCmd() *cobra.Command
```

Flags:
- `--loop-dir`, `--loop-data` (reuse `resolveDataDir`).
- `--job-template` (default `agentloop-job-template`).
- `--agentloop-binary` (default current binary path).
- `--probe` / `--probe-timeout` (off by default).
- `--probe-inside` (hidden; used when re-invoked inside the worker pod).

Behavior:
- Outside K8s (`!k8s.InCluster()`): prints a one-line "preflight skipped: not in a cluster" and exits 0. This keeps `agentloop preflight` safe to wire into a Makefile or CI smoke test.
- Inside K8s: loads each `loop/*/config.yaml`, builds the dispatcher template the same way `schedulerDispatcherFactory` does, runs `preflight.Run` per loop, and prints the report. Exits non-zero if any `Status == Fail`.

### Wire into the scheduler

In `scheduler.go:runScheduler` (around `scheduler.go:114`), after `schedulerDispatcherFactory` succeeds and before the leader-election goroutine, call `preflight.Run` for every loop. Two flags control behaviour:

- `--preflight=warn|fail|off` (default `fail`). `fail` aborts startup on any failing check with the full report on stderr; `warn` logs the report and continues; `off` skips preflight entirely.
- `--preflight-probe` (default `false`) — same flag as the subcommand.

Same wiring for `daemon.go` (it already builds the factory at `daemon.go:120`).

### Manifest changes (`contrib/k8s/agentloop.yaml`)

- Add `"secrets" verbs: ["get"]` to the `Role` (only needed for preflight).
- Document the optional `inject-agentloop` initContainer convention in the comment block above `pod-spec.json`, with an example shape that copies `/usr/local/bin/agentloop` from the leader image into a shared `emptyDir`.

### Tests

- `internal/k8s/preflight/preflight_test.go`: table-driven. Each case is a (PodSpec template + a fake API server returning canned 200/404 for configmaps/secrets) → expected `Report`. The fake API server uses `httptest.Server` and the existing `Client.HTTPClient` injection point (`k8s.go:60`).
- Cases must include: the exact #203 shape (`agentloop-loop` ConfigMap missing) → one failing check that names the ConfigMap; a private image with no pull secret → fail; a public image (ghcr.io) with no pull secret → ok; HOME on bare emptyDir with no credential source → fail; HOME on a Secret-projected volume → ok.
- A separate `scheduler_test.go` case asserts `runScheduler` aborts with a non-zero error containing "preflight" when the factory points at a template whose declared ConfigMaps don't exist, under `--preflight=fail`.
- `main_test.go` smoke test: `agentloop preflight --help` mentions the new flags.

## Out of scope

- Validating that the agent CLI itself (Claude/Codex/Gemini) is installed in the worker image — already covered by the active probe; no separate static check.
- Re-running preflight on every tick. Once at startup is enough; templates rarely change at runtime, and any operator edit can be re-validated by restarting the Deployment or running `kubectl exec … agentloop preflight`.
- Validating cluster-wide RBAC for the worker ServiceAccount (we only validate what's referenced from the template).
