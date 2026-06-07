package agent

import (
	"context"

	"github.com/guettli/agentloop/internal/lock"
)

// Dispatcher launches the agent for one issue and reports whether a previously
// launched instance is still alive.
//
// The local mode (LocalDispatcher) starts acpx as a detached child process on
// the same host and uses /proc to detect liveness — that is agentloop's
// behaviour outside Kubernetes. In Kubernetes the leader runs as a long-lived
// scheduler that cannot fork a per-issue agent into its own Pod's process tree
// (the agent must outlive the Pod's main process for crash-recovery), so a
// Kubernetes dispatcher (see internal/k8s) creates a batch/v1.Job per agent run
// and checks Job status for liveness.
//
// All call sites in internal/loop go through the Runner's dispatcher so the
// rest of the loop code is dispatch-mode agnostic.
type Dispatcher interface {
	// Start launches the agent and returns the lock.Info identifying the
	// running instance. The returned Info is what Live() must accept later.
	Start(ctx context.Context, issue Issue, spec StartSpec) (lock.Info, error)
	// Live reports whether the instance recorded in info is still alive.
	Live(info lock.Info) bool
}

// LocalDispatcher launches acpx as a detached child process on the same host
// (today's behaviour). It is the default dispatcher: outside Kubernetes the
// scheduler/cron-tick paths both wire one in, and tests use the zero value.
type LocalDispatcher struct{}

// Start runs Start (the package-level detached-launch function) and packages
// the result into a lock.Info matching the launched process. The Match string
// is the prompt path — which appears in the agent's argv — so a recycled PID
// cannot later look "still alive".
func (LocalDispatcher) Start(_ context.Context, _ Issue, spec StartSpec) (lock.Info, error) {
	pid, err := Start(spec)
	if err != nil {
		return lock.Info{}, err
	}
	info := lock.Info{PID: pid, Match: spec.PromptPath}
	if start, ok := lock.ProcStarttime(pid); ok {
		info.Start = start
	}
	return info, nil
}

// Live for the local dispatcher delegates to lock.Live (PID + argv-match +
// optional start-time check).
func (LocalDispatcher) Live(info lock.Info) bool { return lock.Live(info) }
