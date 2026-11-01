package loop

import "github.com/guettli/agentloop/internal/agent"

// Reasons staged on the StartFailure of a run that failed before the agent was
// ever prompted. They are quoted verbatim in the infra note and written to
// start-failure.json, so each names the step that actually failed instead of a
// blanket "preflight" — #1401's lesson is that a note reporting a cause it does
// not have is worse than a vague one.
const (
	// reasonPreflight is the worker's own environment preflight
	// (worker_preflight_failed): the Pod exited before the agent started.
	// Spelled as it always was so the operator-facing note for this path is
	// unchanged by the generalisation below.
	reasonPreflight = "preflight"

	// reasonCapabilityProbe is one of the repo's own capability probes
	// (Config.PreflightCommands) failing in the worker preflight. Split from
	// reasonPreflight because it is deterministic per loop: the same probes run
	// for every issue, so it arms the loop-wide probe hold (issue #1481).
	reasonCapabilityProbe = "capability-probe"

	// reasonSessionSetup is `acpx <agent> sessions ensure` failing or exceeding
	// agent.ensureSessionTimeout — the model binds at session creation, so a
	// cold container or a provider retry loop happens inside that bound.
	reasonSessionSetup = "session-setup"

	// reasonWorkspaceSetup is the repo's own workspace setup script.
	reasonWorkspaceSetup = "workspace-setup"

	// reasonQueueDirPreflight is acpx's queue-directory preflight.
	reasonQueueDirPreflight = "queue-dir-preflight"
)

// preAgentFailureReason reports which step failed when a run never reached the
// prompt, as the reason to stage on its StartFailure — or "" when the agent did
// run, in which case the failure belongs to the agent's own restart budget.
//
// It is the single mapping for the class: reviewerStartFailed is expressed in
// terms of it, which keeps that function's documented exclusion of
// worker_preflight_failed true by construction rather than by a second switch
// that has to be remembered.
func preAgentFailureReason(res agent.Result) string {
	switch res.ErrorKind {
	case workerPreflightErrorKind:
		return reasonPreflight
	case capabilityProbeErrorKind:
		return reasonCapabilityProbe
	case agent.EnsureSessionErrorKind:
		return reasonSessionSetup
	case agent.WorkspaceSetupErrorKind:
		return reasonWorkspaceSetup
	case agent.QueueDirPreflightErrorKind:
		return reasonQueueDirPreflight
	}
	return ""
}

// infraNoteSubject opens the infra note with what actually failed. The worker
// Pod really did fail to start for the dispatcher-side reasons handleInfraFailure
// was written for, but a pre-prompt staging failure happens in a Pod that started
// perfectly well — and "worker Pod failed to start" sent a reader of gitops#599
// looking at the cluster for a fault that was in the session setup.
func infraNoteSubject(sf agent.StartFailure) string {
	switch sf.Reason {
	case reasonSessionSetup, reasonWorkspaceSetup, reasonQueueDirPreflight, reasonCapabilityProbe:
		return "the run failed before the agent started"
	}
	return "worker Pod failed to start"
}
