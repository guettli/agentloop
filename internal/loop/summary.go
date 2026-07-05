package loop

import (
	"context"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	forges "github.com/git-pkgs/forge"
	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/lock"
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

// WorkerPodInfoFile is the per-run sidecar carrying the worker Pod's
// identifying info (namespace, pod name, container name, container image,
// node name). Written for every run — success or failure — before
// dispatcher.Cleanup deletes the Job, so the per-run Web UI can render a
// collapsed "Kubernetes" info box on every run (issue #704).
const WorkerPodInfoFile = "worker-pod-info.json"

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
//   - internal/loop/timeline_collect.go uses EndTime and Success to render the
//     collapsed agentloop:timeline block.
//   - internal/webui/data.go uses EndTime, InputTokens and OutputTokens to
//     drive the per-loop token-spent overview.
//
// Keep the JSON layout backwards-compatible: existing sidecars on disk decode
// into this struct without re-writing.
type runStats struct {
	EndTime      time.Time `json:"endTime"`
	InputTokens  int       `json:"inputTokens"`
	OutputTokens int       `json:"outputTokens"`
	Success      bool      `json:"success"`
}

// writeRunStats persists the per-run sidecar at runDir/run-stats.json. Errors
// are intentionally swallowed: a stats write failure must not flip the run's
// outcome.
func writeRunStats(runDir string, res agent.Result, success bool, now time.Time) {
	stats := runStats{
		EndTime:      now.UTC(),
		InputTokens:  res.InputTokens,
		OutputTokens: res.OutputTokens,
		Success:      success,
	}
	path := filepath.Join(runDir, "run-stats.json")
	if data, err := json.Marshal(stats); err == nil {
		_ = os.WriteFile(path, data, 0o644)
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
	// Kind is "infra", "timeout" or "setup" — see classifyRunFailure and
	// startOne. "setup" covers leader-side git/credential-helper failures
	// that abort the run before the worker Pod is dispatched.
	Kind string `json:"kind,omitempty"`
}

// workerPodInfo is the on-disk shape of worker-pod-info.json. Keep the JSON
// layout backwards-compatible: existing sidecars on disk must still decode
// into this struct. See internal/webui/data.go for the read side.
type workerPodInfo struct {
	Namespace      string `json:"namespace,omitempty"`
	PodName        string `json:"podName,omitempty"`
	ContainerName  string `json:"containerName,omitempty"`
	ContainerImage string `json:"containerImage,omitempty"`
	NodeName       string `json:"nodeName,omitempty"`
}

// writePodInfoSidecar persists worker-pod-info.json when the diagnostics
// bundle carries at least one identifying field. Errors are swallowed for
// the same reason writeWorkerDiagnostics swallows its own — a sidecar write
// failure must not flip the run's outcome.
func writePodInfoSidecar(runDir string, diag agent.WorkerDiagnostics) {
	if runDir == "" {
		return
	}
	// Nothing worth persisting: a non-Kubernetes dispatcher (unit tests) or
	// a Pod that was already GC'd before we asked.
	if diag.Namespace == "" && diag.PodName == "" && diag.NodeName == "" && diag.ContainerImage == "" && diag.ContainerName == "" {
		return
	}
	body := workerPodInfo{
		Namespace:      diag.Namespace,
		PodName:        diag.PodName,
		ContainerName:  diag.ContainerName,
		ContainerImage: diag.ContainerImage,
		NodeName:       diag.NodeName,
	}
	if data, err := json.Marshal(body); err == nil {
		_ = os.WriteFile(filepath.Join(runDir, WorkerPodInfoFile), data, 0o644)
	}
}

// writeWorkerDiagnostics fetches whatever post-mortem information the
// dispatcher can still recover about the worker (container log, Pod/Job
// Events) and persists it alongside start-failure.json as worker-pod.log and
// worker-pod-events.txt. It also writes worker-pod-info.json (issue #704) so
// the per-run Web UI can surface the Pod's namespace / pod name / node /
// image on a failed run without a second round-trip. Called from every
// no-output classification site so the per-run Web UI carries the real "why
// did this fail" signal that used to require `kubectl logs job/<name>`
// (issue #671).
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
		log.Printf("worker diagnostics for %s: %v", filepath.Base(runDir), err)
		// Fall through: whatever partial diag was populated is still worth
		// writing.
	}
	if len(diag.PodLog) > 0 {
		body := diag.PodLog
		if diag.PodLogTruncated {
			body = append(body, []byte("\n\n[truncated]\n")...)
		}
		_ = os.WriteFile(filepath.Join(runDir, WorkerPodLogFile), body, 0o644)
	}
	if len(diag.Events) > 0 {
		body := strings.Join(diag.Events, "\n") + "\n"
		_ = os.WriteFile(filepath.Join(runDir, WorkerPodEventsFile), []byte(body), 0o644)
	}
	writePodInfoSidecar(runDir, diag)
}

// writeWorkerPodInfo persists worker-pod-info.json on the success path.
// Called from finishOneAndCleanup before dispatcher.Cleanup deletes the Job,
// so the per-run Web UI can render a "Kubernetes" info box on every run —
// not just failed ones (issue #704).
//
// This is the lightweight counterpart to writeWorkerDiagnostics: it fetches
// only the identifying Pod fields via Dispatcher.PodInfo, avoiding the
// several-KiB log fetch a successful run does not need. Errors are logged,
// not returned; an empty runDir or nil dispatcher is a no-op.
func writeWorkerPodInfo(ctx context.Context, runDir string, d agent.Dispatcher, info lock.Info) {
	if runDir == "" || d == nil {
		return
	}
	diag, err := d.PodInfo(ctx, info)
	if err != nil {
		log.Printf("worker pod info for %s: %v", filepath.Base(runDir), err)
		// Fall through: whatever partial diag was populated is still worth
		// writing.
	}
	writePodInfoSidecar(runDir, diag)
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
	path := filepath.Join(runDir, "start-failure.json")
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
