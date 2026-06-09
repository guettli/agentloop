Now I have enough context to write a concrete plan.

## Problem

When the leader Pod is replaced mid-tick (deploy / keel roll / crash), the `loop-data` PVC survives but the in-flight state is incoherent:

- **Lockfile-vs-Job desync.** `start()` (`internal/loop/loop.go:2026`) writes the in-process label *before* it dispatches the Job and writes the lockfile. If the leader dies between those steps, the new leader's `finish()` (loop.go:788) finds an issue in `InProcessLabel` with **no lockfile**, treats `isHeldLive` as `false`, runs `finishOne` (loop.go:819), can't find a run dir, and fails the issue straight to `NeedSupervisor` — even though the worker Job is still spinning.
- **Stranded Jobs.** The Job keeps running with no one waiting for it. When an operator manually deletes it, the same `finish()` path fires and produces the observed "flipped straight to NeedSupervisor" symptom.
- **Reverse case.** When `start()` did write a lockfile but the Job has since died (OOM, node drain, ActiveDeadline), `JobDispatcher.Live()` (`internal/k8s/dispatcher.go:175`) already returns false, so `finishOne` runs — *but* it can only do something useful if `output.json` exists. For a Job that died before producing output, the only signal the new leader has is "Job is gone or Failed."

The root cause is that the **Job is the durable source of truth** for "is this agent run alive" but the new leader never enumerates Jobs — it only consults lockfiles and trusts InProcessLabel as a proxy.

## Approach

Add a one-shot **reconcile pass** that runs once per leader tenure, per loop, *before* the first `finish()` / `start()` cycle. It rebuilds lockfile state from the live Job set so the existing `finish()` machinery sees an accurate picture and the existing `start()` machinery does not double-dispatch.

The reconcile pass:

1. Lists worker Jobs by label `agentloop.io/loop=<loop>` (a new `Client.ListJobs` call).
2. Buckets them into **live** (`!Status.Done() && Status.Failed == 0`) and **terminated**.
3. For each live Job:
   - Parse `agentloop.io/issue` → issue number `n`.
   - If `r.lockPath(n)` is missing or its `Match` does not equal the Job name, rewrite it with `lock.Info{Match: jobName}` so `finish()`/`isHeldLive` correctly route through `JobDispatcher.Live` and wait for the Job to finish.
   - If the issue does not carry the prompt's `InProcessLabel` (drifted in some prior partial failure), log and leave it — supervisor will see the orphan, but we never silently flip labels behind the user.
4. For each terminated Job: leave the Job in place (TTL=3600s already cleans it up at `internal/k8s/dispatcher.go:143`). The standard `finish()` pass will read its `output.json` if present or escalate to `NeedSupervisor` if not — that's the same path as today and behaves correctly once the lockfile is consistent.
5. For each issue in `InProcessLabel` with **no Job and no lockfile**: this is the failure mode the bug describes — a real orphan with no recoverable state. Escalate via `fail()` with a note like `"agentloop: leader rollover left this issue without a worker Job; escalating."` so the user knows what happened, instead of silently flipping to `NeedSupervisor` via the run-dir-missing branch (which is misleading).

Only the leader runs this; the existing leader-election gate at `scheduler.go:121` is the trigger.

## Concrete changes

### 1. `internal/k8s/job.go` — add `ListJobs`

```go
// JobList is the trimmed v1.JobList shape we read.
type JobList struct {
    Items []Job `json:"items"`
}

// ListJobs returns all Jobs in namespace matching labelSelector
// (e.g. "agentloop.io/loop=foo"). An empty selector lists every Job.
func (c *Client) ListJobs(ctx context.Context, namespace, labelSelector string) ([]Job, error) {
    if namespace == "" {
        namespace = c.Namespace
    }
    path := fmt.Sprintf("/apis/batch/v1/namespaces/%s/jobs", namespace)
    if labelSelector != "" {
        path += "?labelSelector=" + url.QueryEscape(labelSelector)
    }
    var out JobList
    if err := c.do(ctx, http.MethodGet, path, nil, &out); err != nil {
        return nil, err
    }
    return out.Items, nil
}
```

(Add `net/url` import.)

### 2. `internal/agent/dispatcher.go` — extend the interface

```go
type Dispatcher interface {
    Start(ctx context.Context, issue Issue, spec StartSpec) (lock.Info, error)
    Live(info lock.Info) bool
    // Adopt returns the still-live worker handles this dispatcher knows about,
    // keyed by issue number. Called once per leader tenure to reconcile state
    // after a leader rollover. Returns (nil, nil) for dispatchers that have no
    // out-of-process state (LocalDispatcher: a new leader implies a new host,
    // there is nothing to adopt).
    Adopt(ctx context.Context) (map[int]lock.Info, error)
}

func (LocalDispatcher) Adopt(context.Context) (map[int]lock.Info, error) { return nil, nil }
```

### 3. `internal/k8s/dispatcher.go` — implement `Adopt`

```go
func (d *JobDispatcher) Adopt(ctx context.Context) (map[int]lock.Info, error) {
    sel := "agentloop.io/loop=" + d.LoopName
    jobs, err := d.Client.ListJobs(ctx, d.Namespace, sel)
    if err != nil {
        return nil, fmt.Errorf("k8s: list worker jobs: %w", err)
    }
    out := map[int]lock.Info{}
    for _, j := range jobs {
        if j.Status.Done() || j.Status.Failed > 0 {
            continue // dead Job — finish()/TTL will handle it
        }
        nStr := j.Metadata.Labels["agentloop.io/issue"]
        // (Add Labels to ObjectMeta or read via Metadata.Labels on Job — note:
        // currently ObjectMeta has no Labels field; add it as omitempty.)
        n, err := strconv.Atoi(nStr)
        if err != nil || n <= 0 {
            log.Printf("k8s: adopt: skipping job %s with bad issue label %q", j.Metadata.Name, nStr)
            continue
        }
        out[n] = lock.Info{Match: j.Metadata.Name}
    }
    return out, nil
}
```

Job metadata labels: confirm `ObjectMeta` (job.go:19 → look for the type) carries `Labels` — if not, add `Labels map[string]string \`json:"labels,omitempty"\`` to `ObjectMeta`. Worker Pod template labels are already correct; we also need the **Job's own** labels (currently set only on the Pod template at dispatcher.go:152-160). Add the same label block to `Metadata` at dispatcher.go:146 so `ListJobs` selector matches.

### 4. `internal/loop/loop.go` — `Reconcile` method on `Runner`

```go
// Reconcile rebuilds local lock state from the dispatcher's live workers.
// Run once per leader tenure, before the first Run(). Idempotent: safe to
// re-run, but designed to be called at most once per process.
func (r *Runner) Reconcile(ctx context.Context) error {
    live, err := r.dispatcher().Adopt(ctx)
    if err != nil {
        return err
    }
    // 1. For every live worker the dispatcher knows about, ensure the
    //    on-disk lockfile points at it. After a leader rollover the lockfile
    //    may be missing (leader died between start() and lock.Write) or stale
    //    (a previous Run advanced past this Job). Either way, overwriting
    //    with the dispatcher's authoritative handle is correct.
    for n, info := range live {
        path := r.lockPath(n)
        existing, ok, _ := lock.Read(path)
        if ok && existing.Match == info.Match {
            continue
        }
        if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
            return err
        }
        if err := lock.Write(path, info); err != nil {
            return err
        }
        log.Printf("reconcile: adopted worker job %s for issue #%d", info.Match, n)
    }
    // 2. For every in-process issue with no live worker AND no lockfile,
    //    escalate with an explicit "leader rollover orphan" note so the
    //    supervisor sees an honest reason instead of "no agent run found".
    for _, p := range r.Loop.Prompts {
        issues, err := r.Tracker.ListIssuesByLabel(ctx, p.InProcessLabel, false)
        if err != nil {
            return err
        }
        for _, issue := range issues {
            if _, hasLive := live[issue.Number]; hasLive {
                continue
            }
            if _, ok, _ := lock.Read(r.lockPath(issue.Number)); ok {
                continue // existing finish() path will deal with it
            }
            if hasLabel(issue, SupervisorLabel) {
                continue
            }
            log.Printf("reconcile: issue #%d is in %s but has no live worker and no lock; escalating",
                issue.Number, p.InProcessLabel)
            if err := r.fail(ctx, issue,
                "agentloop: leader Pod was replaced while this issue was in progress and its worker Job is gone. Escalating for manual review."); err != nil {
                return err
            }
        }
    }
    return nil
}
```

### 5. `scheduler.go` — call Reconcile once per loop, on the first tick after acquiring leadership

The cleanest place is `runLoopWithDispatcher` (scheduler.go:266), gated by a `sync.Map` of loop-name → once. Wire that map through `tickOnce` from the leader callback so it lives for the leader tenure only:

```go
// In OnStartedLeading (scheduler.go:125):
OnStartedLeading: func(leaderCtx context.Context) {
    log.Printf("scheduler: became leader; starting tick loop at interval %s", opts.Interval)
    var reconciled sync.Map // loopName -> *sync.Once
    if err := tickForever(leaderCtx, opts, dispatcherFactory, &reconciled); err != nil && ...
},
```

Then `tickOnce` / `runLoopWithDispatcher` consult `reconciled` and call `r.Reconcile(ctx)` exactly once before `r.Run(ctx)`:

```go
onceVal, _ := reconciled.LoadOrStore(l.Name, &sync.Once{})
var rcErr error
onceVal.(*sync.Once).Do(func() { rcErr = r.Reconcile(ctx) })
if rcErr != nil {
    log.Printf("loop %s: reconcile: %v", l.Name, rcErr)
    // do not fail the tick — reconcile errors should not stall scheduling
}
return r.Run(ctx)
```

A reconcile failure logs but does not abort the tick: a transient API hiccup must not block all loops indefinitely.

### 6. Outside K8s

`LocalDispatcher.Adopt` returns `(nil, nil)` — leader rollover only happens under K8s, and on a single-host restart `lock.Live` already detects dead PIDs via `/proc`. No behaviour change for the cron / single-shot paths (`scheduler.go:228` already skips the leader-election branch outside the cluster).

## Tests

- **`internal/k8s/job_test.go`** — add `TestListJobs` using the existing `httptest.NewServer` mux pattern: serve a fake `JobList` for `GET /apis/batch/v1/namespaces/ns/jobs?labelSelector=agentloop.io/loop=foo`, assert the selector is URL-encoded.
- **`internal/k8s/dispatcher_test.go`** (new or extend existing) — `TestAdopt` injects a server returning three Jobs: one Active (Status.Active=1), one Complete, one Failed; assert only the Active one appears in the returned map with the correct issue number parsed from `agentloop.io/issue`.
- **`internal/loop/reconcile_test.go`** (new) — three scenarios using the existing `fakeTracker` and a fake `agent.Dispatcher` with controllable `Adopt`:
  1. Live Job, no lockfile present → after `Reconcile`, lockfile exists with the Job name as `Match`.
  2. Live Job, stale lockfile (different Match) → after `Reconcile`, lockfile rewritten.
  3. Issue in `InProcessLabel`, no Job, no lockfile → after `Reconcile`, issue carries `SupervisorLabel` and a comment with the leader-rollover wording.
- **`scheduler_test.go`** — `TestReconcileRunsOnceAfterLeadership` confirms that `r.Reconcile` is called exactly once across multiple ticks within one leader tenure (use a counter in a stub dispatcher's `Adopt`).

## Edge cases worth calling out

- **Job created but `agentloop.io/issue` label missing/malformed.** Log and skip; don't crash the reconcile loop on one bad Job.
- **A live worker for an issue that has since left `InProcessLabel`** (e.g. user manually moved it). Adoption writes the lockfile, but `finish()` won't see the issue. When the worker finishes, the next leader's `finish()` still ignores it — the Job will exit and TTL-clean itself. Acceptable; supervisor visibility for "live Job, no in-process issue" can be a follow-up.
- **Two simultaneous reconciles** are prevented by `sync.Once` per loop. Leader-election prevents two pods from racing here.
- **Reconcile races a fresh `start()` from the same tick.** It can't — `Reconcile` is called *before* `r.Run(ctx)` and they share the same goroutine for that loop.
- **Job's metadata labels must be set, not just the Pod template's.** Today only the PodTemplateSpec carries the labels (dispatcher.go:152-160). The `ListJobs` selector matches on Job labels, so add the same label block to `job.Metadata` at dispatcher.go:146. Without this the reconciler finds no Jobs even when they exist.
- **Comment spam on flapping leaders.** `fail()` posts a GitHub comment. A misconfigured cluster that rolls the leader every tick could spam comments. Mitigation: the SupervisorLabel check at loop.go:801 prevents re-escalating an already-escalated issue, and `Reconcile` checks `hasLabel(issue, SupervisorLabel)` before calling `fail()` — so each orphan is escalated at most once.

## Rollout

- Behind no flag — this is a pure correctness fix for the K8s leader path. Outside K8s, `Adopt` is a no-op.
- No migration: lockfiles, labels, and Job naming are unchanged. The first leader to run with this code reconciles whatever was left behind by the previous leader, including pre-existing orphans.
