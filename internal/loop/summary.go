package loop

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	forges "github.com/git-pkgs/forge"
	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/lock"
	"github.com/guettli/agentloop/internal/modelproxy"
)

// WorkerPodLogFile is the per-run sidecar carrying the worker container's
// stdout+stderr, captured via Dispatcher.Diagnostics whenever the run produced
// no usable output. The per-run Web UI page reads it verbatim so an operator
// can see the underlying failure without shelling into the cluster (issue #671).
const WorkerPodLogFile = "worker-pod.log"

// WorkerPodEventsFile is the per-run sidecar carrying the formatted Pod-and-
// Job Events (FailedScheduling, FailedMount, BackOff, ...) recovered
// alongside the container log. One event per line, sorted so the newest
// entries appear last.
const WorkerPodEventsFile = "worker-pod-events.txt"

// summaryDelimiter introduced the legacy "Agentloop runs" markdown table that
// the loop appended to every issue body. The table has been retired in favour
// of the collapsed agentloop:timeline block (see timeline_render.go), but the
// delimiter constant is retained so cleanBody (snapshot.go) and
// syncIssueUILink still strip the trailing block from issue bodies that were
// written by older loop versions.
const summaryDelimiter = "\n\n---\n---\n"

// runStats is the minimal per-run sidecar persisted to run-stats.json under
// the per-run directory. Consumers:
//
//   - internal/loop/timeline_collect.go uses EndTime, Success and RateLimited
//     to render the collapsed agentloop:timeline block.
//   - internal/webui/data.go uses EndTime, InputTokens and OutputTokens to
//     drive the per-loop token-spent overview, plus the cache-read /
//     cache-write / total breakdown that acpx 0.12 started reporting
//     (issue #809) — the cache-read counter in particular is the number
//     that explains why a long session was cheap, so it earns per-loop
//     aggregation.
//   - retro tooling and future dashboards read ErrorKind so a failed run can be
//     classified ("rate_limit" vs. "other") without re-parsing multi-MB
//     output.json streams (issue #941).
//
// Keep the JSON layout backwards-compatible: every new field is `omitempty`
// so an old sidecar decodes with the new fields as zero, and a freshly
// written sidecar without any cache activity does not carry a wall of
// meaningless zero keys.
type runStats struct {
	EndTime           time.Time `json:"endTime"`
	InputTokens       int       `json:"inputTokens"`
	OutputTokens      int       `json:"outputTokens"`
	CachedReadTokens  int       `json:"cachedReadTokens,omitempty"`
	CachedWriteTokens int       `json:"cachedWriteTokens,omitempty"`
	TotalTokens       int       `json:"totalTokens,omitempty"`
	ContextUsed       int       `json:"contextUsed,omitempty"`
	ContextSize       int       `json:"contextSize,omitempty"`
	CostUSD           float64   `json:"costUSD,omitempty"`
	// Model is the effective model id the run bound to, read from the ACP
	// stream (see agent.Result.Model). It pairs with ContextSize so retro can
	// group cost and failures by model without re-parsing the multi-MB
	// output.json — a 200k-window run and a 1M-window run are otherwise
	// indistinguishable in the sidecar (issue #975). Empty when the stream
	// carried no model id (older acpx builds, or a run that never got past
	// session setup) and on sidecars written before this field existed.
	Model   string `json:"model,omitempty"`
	Success bool   `json:"success"`
	// RateLimited flags an unsuccessful run that finishOne classified as an
	// Anthropic quota event (see rateLimitWait). Retros and the per-issue
	// timeline distinguish these from real agent failures — a quota miss
	// parks the loop in cooldown rather than being actionable (issue #938).
	// Always false when Success is true.
	RateLimited bool `json:"rateLimited,omitempty"`
	// ErrorKind classifies a failure without needing to re-parse output.json.
	// Populated only on failure: "timeout" when the run exceeded its runtime
	// budget — the Job's activeDeadlineSeconds killed the worker mid-flight, or
	// the leader-side watchdog stopped a run that ran past the prompt's budget
	// (issues #974, #1197), the ACP `error.data.errorKind`
	// (e.g. "rate_limit", "authentication_failed") when the agent reported one,
	// otherwise "other" — so retro tooling can tell a 30-minute wall-clock kill
	// from a quota park from a real crash at a glance (issues #941, #974).
	// Absent on successful runs and on sidecars written before this field
	// existed.
	ErrorKind string `json:"errorKind,omitempty"`
}

// writeRunStats persists the per-run sidecar at runDir/run-stats.json. Errors
// are intentionally swallowed: a stats write failure must not flip the run's
// outcome. rateLimited is true when finishOne classified the failure as a
// quota event (see rateLimitWait); it is always false for successful runs.
// timeout is true on the handleTimeout paths (a worker killed mid-flight by
// the Job's activeDeadlineSeconds) and on the leader-side watchdog kill (a live
// run whose elapsed time passed the prompt's budget) — both are runtime-budget
// timeouts, so the sidecar records errorKind:"timeout" instead of the generic
// "other" that would otherwise bucket a 30-minute wall-clock kill together with
// a crash on the first tool call (issues #974, #1197).
//
// The ErrorKind field is populated only when success is false: it carries
// "timeout" for a watchdog kill, the ACP-reported classification from
// res.ErrorKind (e.g. "rate_limit") when the agent reported one, and "other"
// otherwise — so callers passing a zero agent.Result (the agent never wrote a
// result — infra failure, hung watchdog, orphan) still record a non-empty
// errorKind that downstream tooling can bucket against.
func writeRunStats(runDir string, res agent.Result, success, rateLimited, timeout bool, now time.Time) {
	stats := runStats{
		EndTime:           now.UTC(),
		InputTokens:       res.InputTokens,
		OutputTokens:      res.OutputTokens,
		CachedReadTokens:  res.CachedReadTokens,
		CachedWriteTokens: res.CachedWriteTokens,
		TotalTokens:       res.TotalTokens,
		ContextUsed:       res.ContextUsed,
		ContextSize:       res.ContextSize,
		CostUSD:           res.CostUSD,
		Model:             res.Model,
		Success:           success,
		RateLimited:       rateLimited,
	}
	if !success {
		stats.ErrorKind = computeErrorKind(res, timeout)
	}
	path := filepath.Join(runDir, "run-stats.json")
	if data, err := json.Marshal(stats); err == nil {
		_ = os.WriteFile(path, data, 0o644)
	}
}

// computeErrorKind classifies a failed run the same way writeRunStats records
// it: "timeout" for a runtime-budget kill, the ACP-reported res.ErrorKind (e.g.
// "rate_limit", "authentication_failed") when the agent supplied one, and the
// catch-all "other" otherwise. finishOne reuses it for the run.errorKind span
// attribute (issue #1179) so the trace and the persisted run-stats.json never
// disagree on how a given run was classified.
func computeErrorKind(res agent.Result, timeout bool) string {
	switch {
	case timeout:
		return "timeout"
	case strings.Contains(res.ErrorMessage, modelproxy.ProviderCreditMarker):
		return "insufficient_credits"
	case strings.Contains(res.ErrorMessage, modelproxy.ProviderAuthMarker):
		return "model_proxy_auth"
	case res.ErrorKind != "":
		return res.ErrorKind
	default:
		return "other"
	}
}

// startFailure is the per-run sidecar written to start-failure.json when the
// worker never produced any usable output — the Kubernetes classifier's Pod-
// level diagnosis (issue #602). The per-run Web UI page loads it to render a
// "Failure reason" card so operators can distinguish "ImagePullBackOff" from
// "OOMKilled" from "DeadlineExceeded" without shelling into the cluster.
//
// Keep the JSON layout backwards-compatible: existing sidecars on disk must
// still decode into this struct.
type startFailure struct {
	EndTime      time.Time `json:"endTime"`
	Reason       string    `json:"reason"`
	Message      string    `json:"message"`
	AgentStarted bool      `json:"agentStarted"`
	Timeout      bool      `json:"timeout"`
	// Kind is "infra", "timeout", "setup", "capacity" or "oom" — see
	// classifyRunFailure and startOne. "setup" covers leader-side
	// git/credential-helper failures that abort the run before the worker Pod
	// is dispatched. "capacity" means the Pod was dispatched but the scheduler
	// had nowhere to put it, so the run was re-queued rather than failed
	// (issue #1086). "oom" means the worker container was OOM-killed
	// (exit 137), re-queued once then escalated (issue #1175).
	Kind string `json:"kind,omitempty"`
}

// writeWorkerDiagnostics fetches whatever post-mortem information the
// dispatcher can still recover about the worker (container log, Pod/Job
// Events) and persists it alongside start-failure.json as worker-pod.log and
// worker-pod-events.txt. Called from every no-output classification site so
// the per-run Web UI carries the real "why did this fail" signal that used to
// require `kubectl logs job/<name>` (issue #671).
//
// Errors are logged, not returned: a diagnostics-collection failure must
// never flip the run's outcome. An empty runDir or a nil dispatcher is a
// no-op, so callers can call this without pre-checking.
func writeWorkerDiagnostics(ctx context.Context, runDir string, d agent.Dispatcher, info lock.Info) {
	if runDir == "" || d == nil {
		return
	}
	diag, err := d.Diagnostics(ctx, info)
	if err != nil {
		slog.ErrorContext(ctx, "collect worker diagnostics failed",
			"component", "worker-diagnostics", "run", filepath.Base(runDir), "err", err)
		// Fall through: whatever partial diag was populated is still worth
		// writing.
	}
	if len(diag.PodLog) > 0 {
		body := diag.PodLog
		if diag.PodLogTruncated {
			// The capture keeps the tail (where the failure is), so anything
			// dropped is at the start — mark it there, not at the end.
			body = append([]byte("[earlier output truncated]\n\n"), body...)
		}
		_ = os.WriteFile(filepath.Join(runDir, WorkerPodLogFile), body, 0o644)
	} else if diag.PodLogUnavailable != "" {
		// No container log could be fetched (the log endpoint returned a genuine
		// error). Record why, so the UI shows a reason rather than an empty file.
		_ = os.WriteFile(filepath.Join(runDir, WorkerPodLogFile), []byte(diag.PodLogUnavailable+"\n"), 0o644)
	}
	if len(diag.Events) > 0 {
		body := strings.Join(diag.Events, "\n") + "\n"
		_ = os.WriteFile(filepath.Join(runDir, WorkerPodEventsFile), []byte(body), 0o644)
	}
}

// readStartFailure loads an existing start-failure.json sidecar. ok is false
// when the file is absent or unreadable/malformed — callers treat that as "no
// prior sidecar" rather than an error. Used by finishOne to avoid clobbering a
// pre-Pod dispatch cause startOne already recorded (issue #1331).
func readStartFailure(runDir string) (startFailure, bool) {
	if runDir == "" {
		return startFailure{}, false
	}
	data, err := os.ReadFile(filepath.Join(runDir, StartFailureFile))
	if err != nil {
		return startFailure{}, false
	}
	var sf startFailure
	if err := json.Unmarshal(data, &sf); err != nil {
		return startFailure{}, false
	}
	return sf, true
}

// writeStartFailure persists the per-run start-failure.json sidecar. Errors
// are intentionally swallowed: a sidecar write failure must not flip the
// run's outcome or block the caller's own error handling.
func writeStartFailure(runDir string, sf agent.StartFailure, kind string, now time.Time) {
	if runDir == "" {
		return
	}
	body := startFailure{
		EndTime:      now.UTC(),
		Reason:       sf.Reason,
		Message:      sf.Message,
		AgentStarted: sf.AgentStarted,
		Timeout:      sf.Timeout,
		Kind:         kind,
	}
	path := filepath.Join(runDir, StartFailureFile)
	if data, err := json.Marshal(body); err == nil {
		_ = os.WriteFile(path, data, 0o644)
	}
}

// syncIssueUILink upserts the agentloop:ui-link block at the very top of the
// issue body so a reader of the forge issue can jump straight to the agent's
// per-issue view (issue #538). The same call also strips any legacy
// "<!-- agentloop-summary -->" block that older loop versions appended below
// the summaryDelimiter — the "Agentloop runs" markdown table has been
// superseded by the collapsed agentloop:timeline block, so the trailing
// content is removed gradually as each issue body is refreshed.
//
// Idempotent: a body that already carries the UI-link block at the top and no
// legacy summary content short-circuits without a forge write.
//
// The UI-link block is force-topped above the user's description and the plan
// block (#538), but the per-tick wait-state sweep (syncWaitStateForOpenIssues,
// #591) force-tops the agentloop:waitstate block above everything — including
// this one — so the final committed order is wait-state first, UI link second.
//
// Since #900 the per-tick sweep is the authoritative writer of the UI-link
// block: syncTimelineSection applies the ui-link block alongside the
// wait-state and timeline blocks for every open issue on every tick, so an
// issue that never drives a state transition still gets the block. This
// per-transition helper is kept for the callers that already had it wired in
// so the block lands within the same tick as the transition rather than
// waiting for the next sweep.
func (r *Runner) syncIssueUILink(ctx context.Context, issue forges.Issue) error {
	newBody := issue.Body
	if idx := strings.Index(newBody, summaryDelimiter); idx >= 0 {
		newBody = newBody[:idx]
	}
	newBody = forceTopManagedSection(newBody, uiLinkMarker, renderUILinkSection(r.Repo.Name, issue.Number))
	if newBody == issue.Body {
		return nil
	}
	return r.Tracker.UpdateIssueBody(ctx, issue.Number, newBody)
}
