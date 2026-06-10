I have enough context to draft the plan. Writing it now.

# Plan

## Motivation

Two distinct failure shapes are today both bucketed into `finished_fail`:

- **Mid-flight worker termination (the issue we want to fix):** Kubernetes kills the worker Pod with SIGTERM once the Job's `activeDeadlineSeconds` elapses while the agent is still mid-run. `output.json` is non-empty (substantial agent work was streamed) but no terminal `result` was written. `agent.ParseResult` already returns `Crashed=true, Success=false, InputTokens=0, OutputTokens=0`. `finishOne` (`internal/loop/loop.go:937`) takes the transient-retry path → `retryOrFail` → `maybeRestart`, sharing the `MaxRestarts` budget with genuine process crashes and surfacing as `finished_fail` (and eventually `NeedSupervisor` with no hint that the cause was a timeout).
- **Mid-flight Job deadline classification gap:** `JobDispatcher.Classify` (`internal/k8s/dispatcher.go:319`) sees a Job with `Failed=True, Reason=DeadlineExceeded`. If the Pod's container reached `Running`/`Terminated`, `classifyContainerState` short-circuits with `agentStarted=true` and `Classify` returns no signal — so even when the leader runs the classifier, a mid-flight timeout is *intentionally* dropped, treated as agent-side. There is no `timed_out` outcome.

A secondary problem: the per-prompt `Timeout` (`config.Prompt.Timeout`) only drives the in-process `watchdog`; the Job's `activeDeadlineSeconds` comes from `spec.Config.Timeout` — the loop-wide `acpx-config` value (`internal/k8s/dispatcher.go:170`). Operators who raise just `Timeout: 90m` on a long prompt don't actually get a longer Job deadline.

## Concrete changes

### 1. Plumb the per-prompt timeout into the worker Job

- Add `Timeout time.Duration` to `agent.StartSpec` (`internal/agent/agent.go`). Every `dispatch(...)` call site in `internal/loop/loop.go` already has the live `*config.Prompt`; pass `p.Timeout`.
- In `JobDispatcher.Start` (`internal/k8s/dispatcher.go:170`), prefer `spec.Timeout` when non-zero over `spec.Config.Timeout` for `activeDeadlineSeconds`. Keep the `+60s` margin and the devcontainer build margin. Also pass `spec.Timeout` through `runIssueArgs` as `--timeout <secs>` so the worker's acpx invocation matches the Job deadline (replacing the loop-wide `Config.Timeout` for this prompt only).
- Effect: changing `Timeout: 90m` on the heavy prompt actually buys the agent 90 minutes of wall clock, in both the Job and the acpx process.

### 2. Detect mid-flight Job timeout in the dispatcher classifier

Goal: `Classify` can return a *third* state — agent-started-but-timed-out — distinct from infra start-failure and unknown.

- Add `Timeout bool` to `agent.StartFailure` (`internal/agent/dispatcher.go:45`). Set when the Job's terminal condition is `Failed{Reason: "DeadlineExceeded"}` AND the Pod's container reached `Running` or `Terminated` (i.e. `agentStarted=true`). Keep `AgentStarted=true` so the existing "this isn't an infra start-failure" guard in `loop.classifyStartFailure` continues to hold.
- Update `JobDispatcher.Classify` to:
  - When `classifyContainerState` reports `agentStarted=true`, also fetch the Job and check for `Failed{Reason:"DeadlineExceeded"}`. If matched: return `StartFailure{Reason:"DeadlineExceeded", AgentStarted:true, Timeout:true}, true, nil`.
  - Pod-level `Reason: "Evicted"` while the container DID run: optional, leave as-is (still infra-side; agent didn't get to finish).
- Make `Classify` callable in the case where `output.json` was *parsed* (we currently only call it when `agent.ReadResult` returns an error). The new branch: also call it when `res.Crashed==true && res.InputTokens==0 && res.OutputTokens==0`, so a SIGTERM-cut stream gets classified.

### 3. Route a classified timeout through a dedicated lane

- New per-issue meta key `timeoutsKey = "timeouts"` in `internal/loop/locks.go`, reset by `cleanup` like the other per-attempt counters.
- New prompt config field `MaxTimeouts int` (`internal/config/prompt.go`) + `DefaultMaxTimeouts = 3`, validated `>= 0`, parsed via the existing `front-matter` pointer pattern, inherited by `defaults.go` for the built-in code/plan prompts.
- New helper `r.handleTimeout(ctx, p, issue, sf)` in `internal/loop/loop.go`, called from `finishOne` *before* the existing transient-retry path when:
  - `res.Crashed && classifyStartFailure` (re-purposed to surface `Timeout=true`) returns the timeout signal, OR
  - `ReadResult` errored and `Classify` returned `Timeout=true` (Job deleted before output.json was flushed).
  
  Behaviour:
  - Increment `timeoutsKey`.
  - If `count < p.MaxTimeouts`: resume the same acpx session (re-use the existing `maybeRestart` body — extract a shared `resumeSession(ctx, p, issue, resumeBody, counterKey, attemptN, maxN)` helper, so both restart and timeout paths use the same dispatch + label/comment plumbing). Comment text names the cause: *"agentloop: worker exceeded the Job deadline (`activeDeadlineSeconds` = X). Resuming the same acpx session (timeout %d/%d)."*
  - If `count >= p.MaxTimeouts`: `fail(ctx, issue, ...)` with a `repeatedly timed out` message that quotes the budget and the prompt's `Timeout`, instead of the misleading "agent failed".
- Critically: do NOT consume `restartsKey` for timeouts. The three lanes (process crash, infra start-fail, mid-flight timeout) each have their own budget.

### 4. Surface the timeout in stats / metrics / summary

- `tickStats.timedOut int` + `timed_out=%d` in the log line (`internal/loop/stats.go`).
- `metrics.Snapshot.TimedOut int` + `agentloop_tick_timed_out_total` counter (`internal/metrics/metrics.go` + test).
- `runStats` (`internal/loop/summary.go`): add a `Status: "timed_out"` outcome for the per-issue body table so an operator scanning the issue sees "timed_out" instead of "failed".

### 5. Tests

- `internal/k8s/job_test.go`: new `TestJobDispatcherClassifyDeadlineExceededAfterStart` — Pod container Terminated, Job condition `Failed/DeadlineExceeded` → `StartFailure{Reason:"DeadlineExceeded", AgentStarted:true, Timeout:true}, ok=true`. Plus a guard test ensuring the existing `TestJobDispatcherClassifyContainerRanIsNotInfra` keeps returning `ok=false` for a non-deadline post-start failure.
- `internal/k8s/dispatcher_test.go` (or extend `k8s/job_test.go`): assert `Start` uses `spec.Timeout` over `spec.Config.Timeout` for `activeDeadlineSeconds` when both are set.
- `internal/agent/result_test.go`: a fixture for the `success:false, 0-token, non-empty output.json` signature (sawJSON, no result, no error) → `Crashed=true, InputTokens=0, OutputTokens=0`. (Existing crash test likely covers this; verify and extend.)
- `internal/loop/loop_test.go`:
  - `TestRunMidFlightTimeoutResumesSession`: a fake dispatcher whose `Classify` returns `Timeout:true, AgentStarted:true`; finish observes a `Crashed` result with 0 tokens; assert `timeoutsKey=1`, `restartsKey` untouched, issue stays in `InProcessLabel`, comment names the timeout, `stats.timedOut == 1`.
  - `TestRunRepeatedTimeoutsEscalate`: pre-seed `timeoutsKey = MaxTimeouts`; one more timeout escalates to `NeedSupervisor` with "repeatedly timed out" in the comment, not "agent failed".
  - `TestRunCrashIsNotTimeout`: classifier returns `Timeout:false`; existing `MaxRestarts` lane is used and `stats.timedOut == 0`.
  - `TestRunPromptTimeoutFlowsToJob`: end-to-end assertion (mock dispatcher captures the spec) that `prompt.Timeout=90m` produces a `StartSpec.Timeout` of 90m.

### 6. Docs

- One paragraph in `README.md` / `KUBERNETES.md` explaining the three lanes (`maxRestarts`, `maxInfraRetries`, `maxTimeouts`) and that `prompt.Timeout` now governs the worker Job's `activeDeadlineSeconds` (so big prompts should raise it).

## Files touched

- `internal/agent/agent.go` (StartSpec.Timeout)
- `internal/agent/dispatcher.go` (StartFailure.Timeout)
- `internal/k8s/dispatcher.go` (use spec.Timeout for Job deadline; classify DeadlineExceeded-after-start)
- `internal/k8s/job_test.go` (new classify test, new Start deadline test)
- `internal/config/prompt.go` (MaxTimeouts field + default + parse + validate)
- `internal/config/defaults.go` (inherit MaxTimeouts on built-in prompts)
- `internal/loop/locks.go` (timeoutsKey const)
- `internal/loop/loop.go` (plumb p.Timeout into StartSpec; new handleTimeout path; reset timeoutsKey in cleanup; shared resumeSession helper)
- `internal/loop/stats.go` (timedOut counter)
- `internal/loop/summary.go` (Status="timed_out")
- `internal/metrics/metrics.go` + `metrics_test.go`
- `internal/loop/loop_test.go` (4 new tests)
- `README.md` / `KUBERNETES.md`

## Acceptance mapping

- *"timed-out run is logged/counted as a timeout, not a plain failure, and resumes the same session"* → step 3 (`handleTimeout` + `timeoutsKey`) + step 4 (`timed_out` counter / `Status: "timed_out"`).
- *"genuinely too-large task escalates with a 'repeatedly timed out' message"* → step 3 escalation branch with explicit message text.
- *"Tests cover classification (timeout vs agent-failure vs infra-start-failure) and the resume-on-timeout path"* → step 5.
- *"raising the agent/Job timeout per prompt is effective"* → step 1.

## Out of scope (intentional)

- No adaptive timeout (auto-bumping `Timeout` after a timeout). Operators raise it explicitly; the budget exists to stop runaway prompts.
- No change to the in-process `watchdog` semantics (it already kills with `Timeout` and is orthogonal — the watchdog catches *live* agents past budget; this issue is about workers Kubernetes already killed).
- `acpx-config` `timeout` is left as the loop-wide default; per-prompt override now wins where it matters (the Job deadline + acpx `--timeout`).
