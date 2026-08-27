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

"Changed" means *changed since the last dispatch of this job*, not "a push
touched these files". The dedup key is a hash over the current content of every
matched file, and it is compared against the key recorded in
`repo-triggers.json`. Two consequences:

- **The first tick after enabling dispatches immediately.** Nothing was
  recorded before, so the current content differs from nothing. Expect a run
  the moment you opt in and pin, with no commit involved.
- **A revert re-runs.** Content going `A → B → A` produces key A, key B, key A;
  the last recorded key is B, so the return to A dispatches again. The dedup is
  against the previous dispatch, not against all history.

Which cluster and namespace: the Job is created in **agentloop's own namespace,
on the cluster agentloop itself runs in** — not on any cluster the watched repo
happens to describe. There is no way to target another cluster or namespace
from the config.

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

### There is no way to give a repo-triggered Job a credential

This follows from gate 3, but it is the first wall most people hit, so it is
worth stating outright: `volumes`, `volumeMounts`, `envFrom`,
`env[].valueFrom.secretKeyRef` and `imagePullSecrets` are **all** denied, and
the forced ServiceAccount runs with `automountServiceAccountToken: false`. A
repo-triggered Job therefore has:

- no Secret, no ConfigMap, no PVC, no host path,
- no Kubernetes API token,
- no credential of any kind beyond what is baked into its image.

That is the point — the whole gate exists because the config that chooses the
image and command is committed in a repo an agent can write to. But it means
**a job that needs to authenticate to anything is out of scope for this
feature as it stands.** Signing into a cloud API, pushing to a registry, or
SSHing to a host cannot be done here.

Baking the credential into a private image is not a workaround: `imagePullSecrets`
is denied too, so the image must be pullable without credentials — i.e. public —
and a public image with a key in it is a published key.

If your job needs a credential, either use a CronJob or an operator-managed
Deployment (both outside this feature), or extend the clamp with an
*operator-declared* allowlist of Secret names, so the repo config can reference
only what the operator already blessed. The second does not exist today.

### What passes through unchanged

The clamp is a deny-list, so anything not named above reaches the API server
verbatim. Notably that includes **scheduling** fields: `nodeSelector`,
`tolerations` and `affinity` are all allowed (only `nodeName` is denied), so a
pinned config can steer its Pod onto a particular node — including, on a
federated cluster, a virtual node belonging to another cluster. Also passed
through: `resources`, `restartPolicy`, `securityContext` other than
`privileged`, `command`, `args`, and plain `name`/`value` env.

None of these grant access to anything the Pod could not otherwise reach, but
"the clamp denies X" is not the same statement as "the clamp reviews the spec"
— it does not. Read a config before pinning it.

## Config format

Committed in the watched repo under `.agentloop/jobs/*.yaml`, one file per job:

```yaml
name: dns-sync                 # DNS-1123 label; the pin key and Job-name part
on:
  paths:                       # doublestar globs; a change under any triggers
    - "dns/**"
  branches:                    # optional GUARD on the loop's head branch --
    - "main"                   # NOT a way to watch another branch. See below.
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

### `on.branches` narrows; it never widens

Only **one** branch is ever scanned: the loop's `HeadBranch`, which is what the
clone cache tracks. `on.branches` is matched against *that* branch name, so it
can only ever confirm or veto the head branch:

| `on.branches` | loop `HeadBranch` | result |
|---|---|---|
| omitted | `main` | runs on `main` |
| `["main"]` | `main` | runs on `main` — the entry is redundant |
| `["release"]` | `main` | **never runs**, silently |
| `["main", "release"]` | `main` | runs on `main` only |

Writing `branches: ["release"]` does not make agentloop watch `release`; it
makes the job dead. There is no way to trigger from a non-head branch, and
nothing reports the mismatch — the config parses, validates, and is simply
skipped every tick. If you need a second branch, run a second loop.

## From nothing to a running job

The steps are spread across the sections below; in order, and with who does
each, they are:

| # | Who | Where | Do |
|---|---|---|---|
| 1 | operator | cluster | Create the restricted ServiceAccount (**Operator setup**). Once per namespace. |
| 2 | operator | loop config | Set `RepoTriggeredJobs: true` (**Configuration**). Once per loop. |
| 3 | anyone | watched repo | Commit `.agentloop/jobs/<name>.yaml` on the head branch (**Config format**). |
| 4 | agentloop | forge | Next tick: files an **approval** issue with the hash. Nothing runs. |
| 5 | operator | loop config | Copy that hash into `ApprovedJobHashes`, re-import (**Approving a config**). |
| 6 | agentloop | cluster | Next tick: dispatches the Job and files a **job-request** issue. |

Step 4 is not an error — an unpinned config *always* stops there, including the
very first time. If no approval issue appears, the config never reached step 3
or 4: check that `RepoTriggeredJobs` is on, that the file is on the loop's head
branch under `.agentloop/jobs/`, that it parses, and that `on.branches` (if
present) names that head branch — see
[`on.branches` narrows; it never widens](#onbranches-narrows-it-never-widens).

Editing the config later returns you to step 4 with a new hash. Editing only a
*watched file* does not: that changes the trigger hash, not the approval hash,
so it re-runs at the existing pin.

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
- **Instant trigger, on an opted-in loop.** Enabling `RepoTriggeredJobs` also
  subscribes the loop's forge hook to `push` and makes a push wake the tick, so
  a merge is picked up in seconds rather than waiting for the scheduler's
  `--interval` safety net (issue #1224).

  It is opt-in for both, and only for this feature. A push changes no issue's
  `loop/*` state, and on an active repo it is a firehose — the same delivery
  volume issue #616 cut to stop the shared forge quota being exhausted. So a
  loop without repo-triggered jobs never subscribes to push, and a push that
  arrives anyway (a hand-configured hook, or a leftover after the flag is
  turned off) is answered `204` and dropped.

  Only a push to the loop's **head branch** wakes anything. The scan resolves
  that one branch out of the clone cache, and `on.branches` is matched against
  it, so a push to an agent's issue branch, a tag, or a branch deletion cannot
  change what the scan finds — and on a busy loop those are most pushes. They
  are answered `204` and dropped.

  The resulting tick is narrowed too: it runs the repo-trigger scan and skips
  the prompts, the polls and the body sweeps. Nothing else could have changed,
  so scanning for it would spend quota to find nothing. An issue or PR event
  arriving in the same window widens it back to a full tick, and so does the
  periodic safety-net tick — that pass is never narrowed. A narrowed tick is
  logged with `repo_trigger_only=true`, so its zeroed counters are not mistaken
  for an idle loop.

  Turning the flag on takes effect on the loop's next tick — the hook is
  re-installed with the new event set — so there is no need to restart the
  daemon.

## Operational limits

Three things this feature deliberately does not do. Each is easy to work
around once you know about it, and confusing if you do not.

### A hung Job blocks its trigger forever

The dispatched Job gets `backoffLimit: 0` and **no** `activeDeadlineSeconds`,
and neither is configurable from the config file. So:

- Kubernetes never restarts the Pod — one attempt per dispatched Job.
- A container that hangs is neither failed nor succeeded, so the trigger stays
  in phase `running` indefinitely. `retry` does not help: it fires on
  *failure*, and a hung job never fails.
- While it is stuck, a **newer** content version still supersedes it (that path
  does not consult the phase), so a fresh commit unblocks the trigger. But the
  old Pod keeps running.

**Put the timeout in your own command.** `timeout 600 /do-the-thing`, or the
equivalent your image offers, is the only bound available. Do it for anything
that talks to the network.

### Finished Jobs are never cleaned up

`ttlSecondsAfterFinished` is deliberately unset — a TTL would delete the Job,
agentloop would see it missing and re-dispatch, which is a re-run loop. The
cost is that every dispatch leaves a Job object behind forever, and each
attempt is its own Job (`…-a1`, `…-a2`, …), so a flapping job with `retry` set
leaves five per content version.

Nothing prunes them. Delete them by label when they pile up:

```sh
kubectl -n agentloop delete job -l agentloop.io/repo-trigger=<job-name>   --field-selector status.successful=1
```

### One in-flight run per job name

State is keyed by `name`, so a given config has at most one active run. A new
content version replaces the in-flight one in agentloop's bookkeeping — it does
**not** wait for it, and does not delete its Pod. Two Pods can briefly overlap.
If your job is not safe to run concurrently with itself, guard it in the job
(a lock, a lease, an idempotent design), not in the config.
