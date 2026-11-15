package agent

import (
	"context"
	"time"

	"github.com/guettli/agentloop/internal/lock"
)

// Dispatcher launches the agent for one issue and reports whether a previously
// launched instance is still alive.
//
// agentloop's only dispatcher implementation is internal/k8s.JobDispatcher,
// which creates a batch/v1.Job per agent run and checks Job status for
// liveness. The Runner depends on this interface rather than the concrete type
// so the loop package stays decoupled from the k8s client.
type Dispatcher interface {
	// Start launches the agent and returns the lock.Info identifying the
	// running instance. The returned Info is what Live() must accept later.
	Start(ctx context.Context, issue Issue, spec StartSpec) (lock.Info, error)
	// Live reports whether the instance recorded in info is still alive.
	Live(info lock.Info) bool
	// Classify inspects a finished run that produced no usable output and
	// reports whether the failure was infrastructure-side (the worker Pod
	// never reached the agent, e.g. ImagePullBackOff / FailedMount / Job
	// DeadlineExceeded before the container started) or a mid-flight Job
	// timeout (the container DID run but was killed by the Job's
	// activeDeadlineSeconds — see StartFailure.Timeout). ok=true means
	// either signal was identified; ok=false means the classifier has no
	// signal and the caller should treat the failure as a regular agent
	// failure. The loop runner uses this to keep cluster-side breakage from
	// burning the issue's escalation budget (issue #216) and to route
	// mid-flight timeouts through their own resume-and-retry budget
	// (issue #298).
	Classify(ctx context.Context, info lock.Info) (sf StartFailure, ok bool, err error)
	// Adopt enumerates the live agent runs the dispatcher knows about,
	// keyed by issue number. The loop runner calls it at the start of every
	// tick so a freshly-elected leader Pod can re-attach to worker Jobs the
	// previous leader started — by rewriting any missing or stale per-issue
	// lockfile to point at the live worker — instead of treating them as
	// dead and escalating the issue to NeedSupervisor (issue #222). An empty
	// map (or a nil one) means the dispatcher has no live runs to adopt.
	//
	// Implementations must surface only label-state-machine runs
	// (StartSpec.Kind == KindIssue, or the empty default that Start
	// normalises to KindIssue). The mention-answer lane owns its own
	// answer.lock and is intentionally hidden from adoption so the returned
	// map is never mistaken for the issue's agent.lock (issue #852).
	Adopt(ctx context.Context) (map[int]lock.Info, error)
	// Cleanup releases dispatcher-side resources held by a finished run —
	// for the Kubernetes JobDispatcher this deletes the worker Job so it
	// does not sit visible in `kubectl get jobs` (Failed or Complete) for
	// ttlSecondsAfterFinished. The loop runner calls it after finishOne
	// has processed the run's outcome (issue #430). A missing/already-gone
	// resource is not an error. The call is best-effort: a Cleanup failure
	// must not flip the run's outcome, so callers log and move on.
	Cleanup(ctx context.Context, info lock.Info) error
	// Diagnostics captures whatever the dispatcher can still recover about a
	// finished run whose stream produced no usable output — the worker
	// container's log, and any Pod/Job Events (FailedScheduling, FailedMount,
	// BackOff, ...) that name the underlying cause. The loop runner persists
	// the result into the run directory as worker-pod.log and
	// worker-pod-events.txt sidecars so the per-run Web UI can render the
	// same information a human would run `kubectl logs job/<n>` /
	// `kubectl describe pod` to get. Errors are logged, not surfaced — a
	// diagnostics-collection failure must never flip the run's outcome
	// (issue #671).
	Diagnostics(ctx context.Context, info lock.Info) (WorkerDiagnostics, error)
	// WatchdogGrace reports how much wall-clock beyond a prompt's Timeout the
	// leader must wait before treating a still-live run as hung.
	//
	// The leader's watchdog measures elapsed time from the run directory's
	// timestamp, which is created before the run is dispatched, while the
	// agent's own budget only starts ticking once the agent process runs — and
	// the worker deliberately winds down config.DefaultWindDown before that
	// budget to snapshot its environment for a resume (issue #1200). The gap
	// between the two origins is whatever the dispatcher spends getting the
	// agent started: for the Kubernetes JobDispatcher that is Job creation, Pod
	// scheduling, image pull and, in devcontainer mode, the in-Pod image build.
	//
	// Without this allowance the watchdog fires while the worker is still
	// inside its own budget and escalates a healthy run to NeedSupervisor
	// moments before it would have wound down and been resumed (issue #1327).
	// Implementations must return the same allowance they build into their own
	// hard deadline, so the intended ordering holds:
	//
	//	worker wind-down  <  leader watchdog  <  dispatcher hard deadline
	//
	// Zero is valid for a dispatcher whose agent starts immediately.
	WatchdogGrace() time.Duration
}

// WorkerDiagnostics is the post-mortem bundle Dispatcher.Diagnostics returns
// for a finished run that produced no usable output. Any field can be empty
// (the log endpoint 400s while the container is still Waiting, the Pod may be
// gone before we ask for Events, ...). The loop runner writes whatever it got.
type WorkerDiagnostics struct {
	// PodName is the worker Pod inspected. Empty when the Job's Pod was
	// already GC'd (TTL controller / Cleanup ran) or never scheduled.
	PodName string
	// ContainerName is the worker container inside PodName. Empty when the
	// Pod had no ContainerStatuses to point at one.
	ContainerName string
	// PodLog is the raw bytes of the worker container's stdout+stderr, up to
	// whatever byte cap the dispatcher applied. Empty when the container
	// never reached Running (log endpoint 400s) or when the Pod is gone.
	PodLog []byte
	// PodLogTruncated is true when the log was clipped to a tail. Callers
	// surface a "truncated" note in the UI.
	PodLogTruncated bool
	// PodLogUnavailable, when non-empty, explains why no container log could
	// be fetched even though the Pod exists — the log endpoint returned a
	// genuine error (e.g. a 502 from the log proxy) rather than a benign
	// "container still waiting". The loop runner writes it into worker-pod.log
	// so the UI shows why the container log is missing rather than an empty
	// file. The RunStore output.json/stderr remain the primary record.
	PodLogUnavailable string
	// Events is the deduped Pod-and-Job Event list, formatted one entry per
	// slot as "<TIMESTAMP>  <TYPE>  <REASON>  <MESSAGE> (xN)". Callers write
	// it verbatim as worker-pod-events.txt.
	Events []string
}

// StartFailure summarises an infrastructure-side run failure detected by
// Dispatcher.Classify. The loop runner uses Reason+Message to write a
// diagnostic comment on the issue (issue #208) and AgentStarted to decide
// whether the agent ever ran — only !AgentStarted is retried as infra.
type StartFailure struct {
	// Reason is a short token (e.g. "ImagePullBackOff", "FailedMount",
	// "DeadlineExceeded", "BackoffLimitExceeded", "Evicted",
	// "Unschedulable"). Empty when the classifier could not name one.
	Reason string
	// Message is the human-readable diagnostic message. Suitable for
	// posting on the issue.
	Message string
	// AgentStarted is true if the worker container reached Running or
	// Terminated at any point — i.e. the agent did start. The loop runner
	// treats only AgentStarted=false as an infra failure to retry; an
	// AgentStarted=true result falls through to the existing agent-failure
	// retry path, unless Timeout is also set (see below).
	AgentStarted bool
	// Timeout is true when the worker container ran but was killed mid-run
	// because the Job's activeDeadlineSeconds elapsed (SIGTERM). It is set
	// alongside AgentStarted=true and Reason="DeadlineExceeded" so the loop
	// runner can resume the same acpx session against its own timeout
	// budget instead of consuming the agent restart budget (issue #298). A
	// DeadlineExceeded before the container reached Running is reported as
	// an infra start-failure (Timeout=false, AgentStarted=false) so the
	// existing infra-retry path handles it.
	Timeout bool
}

// DevcontainerRef identifies the devcontainer a loop's workers start from:
// Key is a content key (the git tree of .devcontainer/, or of the repo when
// the devcontainer reaches outside it), Commit the base-branch commit it was
// computed at.
type DevcontainerRef struct {
	Key    string
	Commit string
}

// DevcontainerPreparer is implemented by dispatchers that can run a
// devcontainer-mode worker from a prebuilt image (#1516 A3). When
// WantsDevcontainerRef is true, the loop calls UseDevcontainer once per tick,
// before it starts runs, with the base branch's DevcontainerRef, or the zero
// ref when it could not tell. The dispatcher then uses the matching prebuilt
// image, if one exists, and otherwise builds as before. WantsDevcontainerRef
// false (prebuilds off) spares the loop computing the ref.
type DevcontainerPreparer interface {
	WantsDevcontainerRef() bool
	UseDevcontainer(ctx context.Context, ref DevcontainerRef)
}
