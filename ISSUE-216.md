I have what I need. Now writing the plan.

## Background

When a Kubernetes worker Pod fails to start (FailedMount, ImagePullBackOff, evicted, or DeadlineExceeded before the agent process began), the Job ends without `output.json` ever being written. `agent.ReadResult` returns the zero `Result{}` (`Crashed=false`, `Success=false`, no `ErrorMessage`), and `finishOne` (`internal/loop/loop.go:857–881`) falls straight into `r.fail(...)` which adds `NeedSupervisor`. The issue's escalation budget is consumed by a cluster-side problem the agent never saw.

This plan classifies that case as an *infrastructure* failure with its own retry budget, independent from the agent-failure escalation path.

## Goals

- Distinguish "agent ran and failed" (escalate as today) from "Pod never reached the agent" (retry with backoff, only escalate after a separate budget is exhausted).
- Keep the dispatcher abstraction clean: local mode keeps today's behaviour; K8s mode gains a diagnostic path.
- Surface the infra reason on the issue so #208's diagnostic comment piggybacks on the same classification (don't duplicate work — emit the diagnostic from this path).

## Non-goals

- No change to how genuine agent failures (`Success=false` with `ErrorMessage`/`StopReason`/`Crashed=true`) are handled — those still escalate per the existing `MaxRestarts` flow.
- Not adding the `kubectl logs`-style transcript surfacing — only the failure reason and a short message.

## Design

### 1. Dispatcher gains a start-failure classifier

Extend `agent.Dispatcher` (`internal/agent/dispatcher.go:22`) with:

```go
type StartFailure struct {
    Reason  string // short token: "ImagePullBackOff", "FailedMount",
                  // "DeadlineExceeded", "BackoffLimitExceeded", "Evicted", ""
    Message string // human-readable diagnostic (Pod event message / container waiting reason)
    AgentStarted bool // true if any worker container reached Running/Terminated
}

type Dispatcher interface {
    Start(ctx context.Context, issue Issue, spec StartSpec) (lock.Info, error)
    Live(info lock.Info) bool
    // Classify is consulted only when output.json is empty/missing. It returns
    // (StartFailure, true) when the run failed before the agent could write
    // output — i.e. an infra failure that should be retried, not escalated.
    // (_, false) means "no infra failure detected; treat as an agent failure".
    Classify(ctx context.Context, info lock.Info) (StartFailure, bool, error)
}
```

- `LocalDispatcher.Classify` returns `(_, false, nil)` unconditionally. A local agent process either runs or doesn't; the existing `Crashed`/empty-stream paths already cover what's observable.
- `k8s.JobDispatcher.Classify` (`internal/k8s/dispatcher.go`) inspects the Job + first Pod for the Job (via `Client.GetJob` + a new `Client.ListPodsForJob` that GETs `/api/v1/namespaces/{ns}/pods?labelSelector=job-name={job}`) and returns an infra failure when any of the following hold:
  - `Job.Status.Conditions` has `type=Failed` with reason `DeadlineExceeded` or `BackoffLimitExceeded` AND no Pod has a `containerStatuses[0].state.terminated` entry.
  - Pod phase is `Pending` with `containerStatuses[].state.waiting.reason` in `{ImagePullBackOff, ErrImagePull, CreateContainerConfigError, CreateContainerError}`.
  - Pod has `status.conditions` containing `type=PodScheduled` with reason `Unschedulable`, or `type=Initialized` with `reason=FailedMount` (read from Pod events `/api/v1/namespaces/{ns}/events?fieldSelector=involvedObject.name={pod}` for the message).
  - Pod was `Evicted` (status.reason).
  
  In all those cases `AgentStarted=false`. If the worker container reached `Running` or `Terminated` (even with a non-zero exit code), `AgentStarted=true` and Classify returns `(_, false, nil)` — the agent did get to run, so it's an agent failure.

This subsumes #208's diagnostic surfacing: the `Message` returned here is what gets posted on the issue.

### 2. New per-prompt budget and meta keys

`internal/config/prompt.go`:

- Add `const DefaultMaxInfraRetries = 5` near `DefaultMaxRestarts` (`prompt.go:49`). Higher than agent restarts because infra failures are typically transient.
- Add `MaxInfraRetries int` to `Prompt` and `MaxInfraRetries *int` to `frontMatter` (`prompt.go:131`, `prompt.go:224`), with default-when-nil = `DefaultMaxInfraRetries` and validation `>= 0` mirroring `MaxRestarts`.

`internal/loop/locks.go`:

- Add `const infraRetriesKey = "infra-retries"` — counts infra retries within the current run. NOT reset by `cleanup` (the run was never started by the agent, so the per-issue context doesn't include a session yet).
- Add `const infraNextAttemptKey = "infra-next-attempt"` — RFC3339 timestamp of the earliest time the next infra retry may be dispatched (backoff).

Update `cleanup` (`internal/loop/loop.go:1296`) to delete both new keys on terminal transitions (success and supervisor escalation), the same way it deletes `restartsKey`.

### 3. `finishOne` branches on infra-failure classification

In `internal/loop/loop.go:828–882`, after `agent.ReadResult` returns, before the `res.Crashed`/`res.Success` branches, insert a classification step that fires only when `res` looks "empty" (no JSON parsed: `!res.Success && !res.Crashed && res.ErrorMessage == "" && res.StopReason == ""`):

```go
isEmpty := !res.Success && !res.Crashed && res.ErrorMessage == "" && res.StopReason == ""
if isEmpty {
    info, _, _ := lock.Read(r.lockPath(issue.Number))
    if sf, ok, err := r.dispatcher().Classify(ctx, info); err != nil {
        log.Printf("issue %d: classify start failure: %v", issue.Number, err)
    } else if ok && !sf.AgentStarted {
        return r.handleInfraFailure(ctx, p, issue, runDir, sf)
    }
}
```

`Classify` errors are logged and the run falls through to the existing agent-failure path — better to occasionally over-escalate than to silently loop on a buggy classifier.

### 4. `handleInfraFailure` retries with backoff or escalates

New method in `internal/loop/loop.go` (next to `maybeRestart`):

```go
func (r *Runner) handleInfraFailure(ctx context.Context, p *config.Prompt,
    issue forges.Issue, runDir string, sf agent.StartFailure) error {
    st := r.store(issue.Number)
    count, _ := readCounter(st, infraRetriesKey)

    // Always release the lock and rewind the label so the next tick (or any
    // operator who clears NeedSupervisor) starts cleanly.
    _ = lock.Release(r.lockPath(issue.Number))

    if p.MaxInfraRetries <= 0 || count >= p.MaxInfraRetries {
        // Budget exhausted (or disabled): escalate, but with an explicit
        // "infra failure" note so a supervisor sees this is cluster-side.
        note := fmt.Sprintf(
            "agentloop: worker Pod failed to start (%s): %s. Infra retry budget exhausted (%d/%d).",
            sf.Reason, sf.Message, count, p.MaxInfraRetries)
        r.stats.infraEscalated++
        return r.fail(ctx, issue, note)
    }

    next := count + 1
    delay := infraBackoff(next) // see below
    if err := st.Set(infraRetriesKey, strconv.Itoa(next)); err != nil {
        return err
    }
    if err := st.Set(infraNextAttemptKey, r.now().Add(delay).Format(time.RFC3339)); err != nil {
        return err
    }
    // Move the issue back to InputLabel so start() re-dispatches it on a later
    // tick (after the backoff window has elapsed; see start() gate below).
    if err := r.Tracker.SetLabels(ctx, issue.Number, withLoopLabel(issue, p.InputLabel)); err != nil {
        return err
    }
    // Clean the failed-to-start run dir's bookkeeping. Do NOT touch
    // restartsKey/sessionKey: the agent never started, so there is no agent
    // session and the agent retry budget is unaffected.
    _ = st.Delete(promptKey)
    writeRunStats(runDir, agent.Result{}, false, r.now())

    note := fmt.Sprintf(
        "agentloop: worker Pod failed to start (%s): %s. Retrying after %s (attempt %d/%d).",
        sf.Reason, sf.Message, delay, next, p.MaxInfraRetries)
    r.stats.infraRetried++
    if err := r.Tracker.CreateComment(ctx, issue.Number, note); err != nil {
        return err
    }
    if refreshed, err := r.Tracker.GetIssue(ctx, issue.Number); err == nil {
        _ = r.updateIssueSummary(ctx, refreshed)
    }
    return nil
}

// infraBackoff is exponential, capped: 30s, 1m, 2m, 4m, 8m, …, max 30m.
func infraBackoff(attempt int) time.Duration {
    base := 30 * time.Second
    d := base << (attempt - 1)
    if d > 30*time.Minute || d <= 0 {
        d = 30 * time.Minute
    }
    return d
}
```

### 5. `start()` honors the backoff window

`internal/loop/loop.go:1871` `start`: when iterating the InputLabel issues, skip any whose `infraNextAttemptKey` is in the future. Implemented by a small helper that reads the key and compares against `r.now()`. On dispatch success (or once the issue terminally transitions), the key is cleared by `cleanup`.

The existing per-issue rate-limit (`st.RateLimitOK`) also still applies, so a thrashing infra retry can't outrun the loop-level rate limiter.

### 6. Stats and Web UI

`internal/loop/stats.go`: add `infraRetried` and `infraEscalated` counters, log them in the tick summary so operators see infra-failure activity at a glance.

`internal/webui/data.go`: render the infra retry count from `infraRetriesKey` alongside the existing restart count so a supervisor can see "this issue has been infra-retried 3 times" without reading meta files.

### 7. Tests

- `internal/agent/dispatcher_test.go`: assert `LocalDispatcher.Classify` always returns `(_, false, nil)`.
- `internal/k8s/dispatcher_test.go`: new table-driven test feeding fake Job + Pod + Event JSON through a stub `Client`, covering: ImagePullBackOff, FailedMount, DeadlineExceeded-before-start, Evicted, and the negative case (Pod ran and exited non-zero → not an infra failure).
- `internal/loop/loop_test.go`: add cases driving `finishOne` with
  1. empty `output.json` + classifier returning `(_,true,_)` with budget remaining → issue moves back to InputLabel, `infra-retries` increments, comment posted, `restarts` untouched, NO `NeedSupervisor` label.
  2. same but budget exhausted → `NeedSupervisor` added, comment names "Infra retry budget exhausted".
  3. empty `output.json` + classifier returning `(_,false,_)` (AgentStarted=true, e.g. exit non-zero) → existing escalation path runs, `infra-retries` untouched.
  4. classifier error → fall through to existing escalation, `infra-retries` untouched.
- `internal/loop/loop_test.go`: a test for `start()` that an issue with `infra-next-attempt` in the future is skipped, and one with the timestamp in the past is dispatched.
- `internal/config/prompt_test.go`: default value, explicit override, negative-int rejection for `maxInfraRetries`.

### 8. Documentation

- `README.md`: under "Per-prompt configuration", document `maxInfraRetries`, what counts as an infra failure, and the backoff schedule.
- `AGENTS.md`: short note that the loop now distinguishes infra failures from agent failures so future contributors don't reintroduce the conflation.

## Files touched

- `internal/agent/dispatcher.go` — interface gains `Classify`, plus `StartFailure` type; `LocalDispatcher.Classify`.
- `internal/k8s/dispatcher.go` — `JobDispatcher.Classify` implementation.
- `internal/k8s/k8s.go` — new `Client.ListPodsForJob` and `Client.ListEvents` helpers (small additions, mirroring existing `GetJob`).
- `internal/config/prompt.go` + `prompt_test.go` — `MaxInfraRetries`, default, validation.
- `internal/loop/locks.go` — `infraRetriesKey`, `infraNextAttemptKey`.
- `internal/loop/loop.go` — `finishOne` classification branch, `handleInfraFailure`, `infraBackoff`, `start()` backoff gate, `cleanup` extension.
- `internal/loop/stats.go` — counters + log line.
- `internal/loop/loop_test.go`, `internal/k8s/dispatcher_test.go`, `internal/agent/dispatcher_test.go` — coverage above.
- `internal/webui/data.go` — surface infra retry count.
- `README.md`, `AGENTS.md` — docs.

## Open questions / risks

- **Classifier false positives.** If `Classify` incorrectly reports an infra failure when the agent actually crashed, we'd loop the issue forever (until `MaxInfraRetries`). Mitigated by gating on `AgentStarted=false` (container never reached Running/Terminated) and by the bounded budget. If observed in practice, tighten the criteria; we never silently swallow — every retry is commented.
- **Pod GC.** A finished Job's Pod may be garbage-collected by Kubernetes before `Classify` runs. When `ListPodsForJob` returns empty we can still read `Job.Status.Conditions`: a `Failed` condition with `reason=DeadlineExceeded` AND `Status.Active=0, Succeeded=0` is the only signal we get, and we conservatively treat it as an infra failure only when the Job's `Failed` count is 0 (true backoffLimit exhaustion implies the Pod ran). A Job with `Failed >= 1` is treated as agent-side.
- **Relationship to #208.** This plan absorbs #208: the infra diagnostic comment posted by `handleInfraFailure` is exactly what #208 asked for. Close #208 as part of this change rather than duplicating the diagnostic path.
- **`MaxInfraRetries=0` semantics.** Zero disables infra-retry entirely — a worker Pod startup failure goes straight to `NeedSupervisor` (today's behaviour). Set in the per-prompt config when an operator wants the legacy strict semantics.
