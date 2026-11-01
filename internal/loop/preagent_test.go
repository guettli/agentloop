package loop

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/lock"
)

// stageSessionSetupFailure sets up a finished run of a NON-review prompt whose
// output.json is the staging-failure record agent.Run writes when `acpx sessions
// ensure` exceeds its own bound — the shape that parked sharedinbox #930, #937
// and #946 on NeedSupervisor.
//
// The dispatcher deliberately reports no start failure of its own: the worker Pod
// ran and exited normally, which is why this class used to fall through to the
// agent restart budget.
func stageSessionSetupFailure(t *testing.T, r *Runner, n int) {
	t.Helper()
	if err := os.MkdirAll(r.cloneDir(n), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := lock.Write(r.lockPath(n), lock.Info{Match: "worker-job"}); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(n).CreateRun(now().Add(-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	cause := fmt.Errorf("agent %q: ensureSession failed: acpx sessions ensure %q: "+
		"exceeded the %s session-setup timeout: signal: terminated: ",
		"claude", fmt.Sprintf("agentloop-r-issue-%d-plan", n), 5*time.Minute)
	if err := agent.WritePreflightFailure(runDir, agent.EnsureSessionErrorKind, cause); err != nil {
		t.Fatal(err)
	}
	if err := r.store(n).Set(promptKey, "plan"); err != nil {
		t.Fatal(err)
	}
	if err := r.store(n).Set(sessionKey, fmt.Sprintf("agentloop-r-issue-%d", n)); err != nil {
		t.Fatal(err)
	}
}

// A session-setup failure is not an agent crash: nothing was ever prompted, so
// there is no session for maybeRestart to resume and its same-signature branch
// escalated on the SECOND occurrence. Seven sharedinbox issues reached
// NeedSupervisor that way, four of them while the host was barely loaded. The
// run must ride MaxInfraRetries instead, exactly as the review lane already does.
func TestRunSessionSetupFailureRidesInfraBudget(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	r.Dispatcher = &infraTestDispatcher{}
	stageSessionSetupFailure(t, r, 1)

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	got := labelsOf(f, 1)
	if contains(got, SupervisorLabel) {
		t.Fatalf("a session-setup failure with budget left must not escalate, labels = %v", got)
	}
	if !contains(got, "loop/plan") || contains(got, "loop/plan-in-process") {
		t.Fatalf("the issue must go back to InputLabel for re-dispatch, labels = %v", got)
	}
	if v, ok, _ := r.store(1).Get(infraRetriesKey); !ok || v != "1" {
		t.Fatalf("infra-retries counter = (%q, %v), want (\"1\", true)", v, ok)
	}
	if v, ok, _ := r.store(1).Get(infraNextAttemptKey); !ok || v == "" {
		t.Fatalf("infra-next-attempt timestamp not set: (%q, %v)", v, ok)
	}
	// The whole point: the agent's own budget is for agent-side failures.
	if _, ok, _ := r.store(1).Get(restartsKey); ok {
		t.Errorf("restarts counter must be untouched by a session-setup failure")
	}

	c := latestRunStatus(t, r, 1)
	if c == "" {
		t.Fatalf("no diagnostic run-status note recorded")
	}
	for _, want := range []string{reasonSessionSetup, "session-setup timeout", "Retrying after"} {
		if !strings.Contains(c, want) {
			t.Errorf("run-status note missing %q in %q", want, c)
		}
	}
	// The Pod started fine — saying otherwise sends the reader to the cluster
	// for a fault that is in the session setup (how gitops#599 was misread).
	if strings.Contains(c, "worker Pod failed to start") {
		t.Errorf("note blames the worker Pod for a session-setup failure: %q", c)
	}
}

// The fix must not turn a deterministic fault into an endless retry: once the
// infra budget is spent, the issue still escalates — just later, and with a note
// that names the real step.
func TestRunSessionSetupFailureEscalatesWhenInfraBudgetSpent(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	r.Dispatcher = &infraTestDispatcher{}
	for _, p := range r.Repo.Prompts {
		p.MaxInfraRetries = 1
	}

	// Attempt 1 spends the budget.
	stageSessionSetupFailure(t, r, 1)
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("attempt 1: Run: %v", err)
	}
	if got := labelsOf(f, 1); contains(got, SupervisorLabel) {
		t.Fatalf("attempt 1 must not escalate, labels = %v", got)
	}
	if err := r.store(1).Delete(infraNextAttemptKey); err != nil {
		t.Fatal(err)
	}
	if err := f.SetLabels(context.Background(), 1, []string{"loop/plan-in-process"}); err != nil {
		t.Fatal(err)
	}

	// Attempt 2 finds the budget exhausted.
	stageSessionSetupFailure(t, r, 1)
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("attempt 2: Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, SupervisorLabel) {
		t.Fatalf("an exhausted infra budget must escalate, labels = %v", got)
	}
}

// preAgentFailureReason is the single definition of the class, so pin both what
// it includes and what it must keep out.
func TestPreAgentFailureReason(t *testing.T) {
	for _, tc := range []struct {
		kind string
		want string
	}{
		{workerPreflightErrorKind, reasonPreflight},
		{capabilityProbeErrorKind, reasonCapabilityProbe},
		{agent.EnsureSessionErrorKind, reasonSessionSetup},
		{agent.WorkspaceSetupErrorKind, reasonWorkspaceSetup},
		{agent.QueueDirPreflightErrorKind, reasonQueueDirPreflight},
		{"", ""},
		{"other", ""},
		// An agent that ran and then failed keeps the restart budget.
		{"api_error", ""},
	} {
		if got := preAgentFailureReason(agent.Result{ErrorKind: tc.kind}); got != tc.want {
			t.Errorf("preAgentFailureReason(%q) = %q, want %q", tc.kind, got, tc.want)
		}
	}

	// reviewerStartFailed is expressed over the same mapping and must still
	// exclude worker_preflight_failed — #1366 routes that one fleet-wide, and
	// parking only the review lane for it would misname the fault.
	if reviewerStartFailed(agent.Result{ErrorKind: workerPreflightErrorKind}) {
		t.Error("reviewerStartFailed must not claim a worker preflight failure")
	}
	if !reviewerStartFailed(agent.Result{ErrorKind: agent.EnsureSessionErrorKind}) {
		t.Error("reviewerStartFailed must still claim a session-setup failure")
	}
}

// The infra note's subject follows the staged reason, so the dispatcher-side
// paths keep the message they always had.
func TestInfraNoteSubject(t *testing.T) {
	for _, tc := range []struct{ reason, want string }{
		{"ImagePullBackOff", "worker Pod failed to start"},
		{reasonPreflight, "worker Pod failed to start"},
		{reasonSessionSetup, "the run failed before the agent started"},
		{reasonWorkspaceSetup, "the run failed before the agent started"},
		{reasonCapabilityProbe, "the run failed before the agent started"},
		{reasonQueueDirPreflight, "the run failed before the agent started"},
	} {
		if got := infraNoteSubject(agent.StartFailure{Reason: tc.reason}); got != tc.want {
			t.Errorf("infraNoteSubject(%q) = %q, want %q", tc.reason, got, tc.want)
		}
	}
}
