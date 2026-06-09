package agent

import (
	"context"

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
}
