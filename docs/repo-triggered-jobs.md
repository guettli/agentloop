# Repo-triggered jobs

Run a Kubernetes Job when watched files in a git repo change — for example a
rarely-changing DNS zone under `dns/` — with no standing operator and no CronJob
polling lag. DNS is only the example; the mechanism is generic. (Issue #1209.)

This is an **operator/deployment** feature (it creates cluster Jobs under a
ServiceAccount), so it lives here rather than in the Web UI docs — see
[KUBERNETES.md](../KUBERNETES.md).

## The shape

A repo change does **not** run a Job directly. Each tick, agentloop scans the
loop's clone-cache checkout for job configs, and for any config that is both
**enabled** and **pinned** and whose watched content **changed**, it:

1. dispatches a policy-clamped Job, and
2. files a **job-request issue** — the durable record of that run (labelled
   `agentloop.io/repo-trigger`), deduplicated on a creator-supplied `dedupKey`.

Think of it as an async RPC: the config is the method, the issue is the call
record, the Job is the work.

## Security model — three independent gates

A file committed in the repo that runs a container is a privilege path: anyone
who can push to a watched branch (including an agentloop agent that authors
commits) could otherwise get code execution in the cluster. Three gates stand in
the way, none skippable:

1. **Opt-in per loop.** Off unless the operator sets `RepoTriggeredJobs` on the
   loop's config. A YAML file appearing in the repo does nothing on a loop that
   has not opted in.
2. **Pin by content hash.** A config runs only at a content hash the operator
   has listed in `ApprovedJobHashes` (`job-name → hash`). A new or edited config
   yields a new hash and will **not** run until the operator pins that exact
   version; instead agentloop files an *approval* issue
   (`agentloop.io/repo-trigger-approval`) carrying the hash to pin. This is an
   allowlist of exact content, so a malicious or agent-authored edit cannot run
   itself.
3. **Policy clamp.** Even a pinned config is dispatched under a fixed namespace
   (agentloop's), a restricted ServiceAccount with
   `automountServiceAccountToken: false`, and a hard **deny** on any field that
   could read a Secret or escape the namespace: `volumes`, `volumeMounts`,
   `envFrom`, `env[].valueFrom.secretKeyRef`/`configMapKeyRef`,
   `serviceAccountName` overrides, `hostNetwork`/`hostPID`/`hostIPC`,
   `imagePullSecrets`, and `securityContext.privileged`. A config that sets any
   of these is rejected (the approval issue explains why) rather than silently
   stripped.

On an enabled loop, **push access to a matched branch plus an operator pin
equals job-execution rights** — grant both deliberately.

## Config format

Committed in the watched repo under `.agentloop/jobs/*.yaml`, one file per job:

```yaml
name: dns-sync                 # DNS-1123 label; the pin key and Job-name part
on:
  paths:                       # doublestar globs; a change under any triggers
    - "dns/**"
  branches:                    # optional; empty = the loop's head branch only
    - "main"
retry: 30m                     # optional; coarse re-dispatch interval on failure (issue #1212); omitted/0 = run once
job:                           # the Pod spec (the Job's spec.template.spec)
  restartPolicy: Never
  containers:
    - name: run
      image: reg.example.com/dns-sync:1
      command: ["/sync"]
      env:
        - name: ZONE
          value: example.com
```

`job` is the **Pod spec** only. agentloop supplies the Job, metadata, namespace,
ServiceAccount, and `automountServiceAccountToken` — the clamp overrides or
rejects any attempt to set those.

## Approving a config

When agentloop reports a config as pending, copy the hash from the approval
issue into the loop's `ApprovedJobHashes`, e.g.:

```yaml
ApprovedJobHashes:
  dns-sync: 0123456789abcdef0123456789abcdef
```

Re-import the loop config. On the next tick the pinned config runs and the
approval issue can be closed. Editing the config later changes its hash and
requires a fresh pin.

## Operator setup

Create the restricted ServiceAccount the clamp forces (default name
`agentloop-repo-job`, or whatever `RepoJobServiceAccount` names) in agentloop's
namespace — minimal or zero RBAC, and no
mounted token is needed since the jobs talk to no one:

```yaml
apiVersion: v1
kind: ServiceAccount
metadata:
  name: agentloop-repo-job
  namespace: agentloop
automountServiceAccountToken: false
```

## Configuration (operator)

Per-loop config knobs (issue #1213):

- `RepoTriggeredJobs` — the opt-in flag (above).
- `ApprovedJobHashes` — the pin list (above).
- `RepoJobServiceAccount` — override the restricted ServiceAccount the clamp
  forces onto every Job. Empty uses the built-in default `agentloop-repo-job`.
- `RepoJobAllowedRegistries` — an allowlist of image prefixes. When non-empty, a
  config whose container image is not from an allowed registry is rejected by
  the clamp. Empty disables the registry check.

```yaml
RepoJobServiceAccount: restricted-runner
RepoJobAllowedRegistries:
  - reg.example.com/
  - ghcr.io/guettli/
```

## Dedup and lifecycle

- **Two distinct hashes.** The *trigger hash* — over the sorted
  `(path, git-blob-SHA)` set of matched files plus the config bytes — is the
  dedup key: identical content never re-runs. The *approval hash* — over the
  config bytes — is the operator pin. The per-trigger last-dispatched key is
  stored in `repo-triggers.json` at the loop root, not derived from issue
  archaeology.
- **No `ttlSecondsAfterFinished`.** A TTL would delete the finished Job;
  agentloop would see it missing and recreate it — an unwanted re-run loop.
  Without a TTL the finished Job sits inert.
- **Retry (issue #1212).** With `retry` set to a Go duration, a failed Job is
  re-dispatched on that coarse interval, each attempt as its own Job
  (attempt-suffixed name), up to a hard cap of 5 attempts. On success the
  job-request issue is commented and closed; on exhaustion it is commented
  ("giving up"), left open for a human, and a notification fans out through
  `SupervisorNotifyURLs`. `retry` omitted or `0` means run once. A newer content
  version supersedes any in-flight retry rather than stacking. Per-attempt state
  lives in `repo-triggers.json`.
- **Instant trigger.** The existing forge push-webhook wake makes a push to the
  watched repo prod the tick promptly; no new inbound endpoint.
