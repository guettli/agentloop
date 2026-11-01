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

const probeFailureDetail = "dagger: cannot reach engine host 10.0.0.7: connection timed out"

// stageProbeFailure sets up a finished plan run whose output.json is the record
// the worker writes when one of the repo's capability probes fails — the shape
// that escalated seven sharedinbox issues one by one (issue #1481).
func stageProbeFailure(t *testing.T, r *Runner, n int) {
	t.Helper()
	if err := os.MkdirAll(r.cloneDir(n), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := lock.Write(r.lockPath(n), lock.Info{Match: "worker-job"}); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(n).CreateRun(r.now().Add(-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	cause := fmt.Errorf("worker preflight: capability probe %q failed: exit status 1\n%s",
		"bash scripts/worker_dagger_tunnel.sh", probeFailureDetail)
	if err := agent.WritePreflightFailure(runDir, capabilityProbeErrorKind, cause); err != nil {
		t.Fatal(err)
	}
	if err := r.store(n).Set(promptKey, "plan"); err != nil {
		t.Fatal(err)
	}
}

// The core of issue #1481: the first probe failure takes the ordinary per-issue
// infra retry, the second in a row — on a different issue — parks the loop, and
// neither escalates. The park is raised once (one comment, one notification) and
// pauses dispatch for every other issue of the loop.
func TestConsecutiveProbeFailuresParkTheLoop(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	r.Dispatcher = &infraTestDispatcher{}
	notifier := &recordedNotifier{}
	r.Notifier = notifier

	stageProbeFailure(t, r, 1)
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("first failure: Run: %v", err)
	}
	if v, ok, _ := r.store(1).Get(infraRetriesKey); !ok || v != "1" {
		t.Fatalf("a single probe failure must take the infra retry, infra-retries = (%q, %v)", v, ok)
	}
	if _, active, err := r.activeProbeHold(); err != nil || active {
		t.Fatalf("one failure must not park the loop (active=%v err=%v)", active, err)
	}

	f.add(2, "guettli", "open", "loop/plan-in-process")
	stageProbeFailure(t, r, 2)
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("second failure: Run: %v", err)
	}
	h, active, err := r.activeProbeHold()
	if err != nil || !active {
		t.Fatalf("the second consecutive failure must park the loop (active=%v err=%v)", active, err)
	}
	if !strings.Contains(h.Detail, "worker_dagger_tunnel.sh") || !strings.Contains(h.Detail, "connection timed out") {
		t.Errorf("hold detail must name the probe and its output, got %q", h.Detail)
	}
	got := labelsOf(f, 2)
	if contains(got, SupervisorLabel) {
		t.Fatalf("a parked loop must not escalate, labels = %v", got)
	}
	if !contains(got, "loop/plan") {
		t.Fatalf("the issue must wait at its input label, labels = %v", got)
	}
	if _, ok, _ := r.store(2).Get(infraRetriesKey); ok {
		t.Error("the parked issue must not spend its infra budget")
	}
	if len(f.comments[2]) != 1 || !strings.Contains(f.comments[2][0], "connection timed out") {
		t.Errorf("want one park comment carrying the cause, got %v", f.comments[2])
	}
	if calls := notifier.snapshot(); len(calls) != 1 {
		t.Fatalf("want exactly one notification, got %d: %v", len(calls), calls)
	} else if !strings.Contains(calls[0].title, "capability probe") {
		t.Errorf("notification title = %q", calls[0].title)
	}
	if r.stats.probeHeld != 1 || r.stats.probeHoldActive != 1 {
		t.Errorf("stats probeHeld=%d probeHoldActive=%d, want 1 and 1", r.stats.probeHeld, r.stats.probeHoldActive)
	}

	// The park gates dispatch loop-wide: a fresh issue is not eligible, and the
	// skip is reported once per tick as a loop-level cause.
	f.add(3, "guettli", "open", "loop/plan")
	ok, reason, loopLevel, err := r.eligible(*f.issues[3])
	if err != nil {
		t.Fatal(err)
	}
	if ok || !loopLevel || !strings.Contains(reason, "capability probe") {
		t.Errorf("eligible = (%v, %q, loopLevel=%v), want a loop-level probe-hold skip", ok, reason, loopLevel)
	}
	// infraTestDispatcher.Start fails the test's Run if anything is dispatched.
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("parked tick: Run: %v", err)
	}
}

// After the backstop elapses the loop re-probes; failing the same way again is
// the same episode, so it re-arms silently instead of commenting and notifying
// every 30 minutes (#799).
func TestProbeHoldReArmIsSilent(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	r.Dispatcher = &infraTestDispatcher{}
	notifier := &recordedNotifier{}
	r.Notifier = notifier
	clock := now()
	r.Now = func() time.Time { return clock }
	if err := r.writeProbeHold(probeHoldFile{Failures: 1}); err != nil {
		t.Fatal(err)
	}

	stageProbeFailure(t, r, 1)
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("arm: Run: %v", err)
	}
	first, _, _ := r.activeProbeHold()

	clock = clock.Add(probeHoldBackstop + time.Minute)
	if err := f.SetLabels(context.Background(), 1, []string{"loop/plan-in-process"}); err != nil {
		t.Fatal(err)
	}
	stageProbeFailure(t, r, 1)
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("re-arm: Run: %v", err)
	}
	h, active, err := r.activeProbeHold()
	if err != nil || !active {
		t.Fatalf("the re-probe's failure must re-arm the hold (active=%v err=%v)", active, err)
	}
	if !h.ArmedAt.Equal(first.ArmedAt) {
		t.Errorf("ArmedAt moved on a re-arm of the same cause: %v -> %v", first.ArmedAt, h.ArmedAt)
	}
	if calls := notifier.snapshot(); len(calls) != 1 {
		t.Errorf("a re-arm of the same cause must not notify again, got %d notifications", len(calls))
	}
	if len(f.comments[1]) != 1 {
		t.Errorf("a re-arm of the same cause must not comment again, got %v", f.comments[1])
	}
}

// A run that gets past the probes ends the streak and releases a park. Any
// later failure then starts from one again: per-issue retry, no park.
func TestRunPastTheProbesReleasesTheHold(t *testing.T) {
	f := newFake()
	r := newRunner(t, f, "")
	ctx := context.Background()
	if err := r.writeProbeHold(probeHoldFile{Failures: 3, Until: now().Add(time.Hour), ArmedAt: now()}); err != nil {
		t.Fatal(err)
	}
	// A run that failed in the agent's own work passed the probes.
	if !probesPassed(agent.Result{ErrorKind: "api_error", ErrorMessage: "overloaded"}) {
		t.Fatal("a run that failed after the preflight must count as passing the probes")
	}
	if err := r.releaseProbeHold(ctx); err != nil {
		t.Fatal(err)
	}
	if h, err := r.readProbeHold(); err != nil || h.Failures != 0 || !h.Until.IsZero() {
		t.Fatalf("release must remove the record, got %+v err=%v", h, err)
	}
	if cd, err := r.getCooldownFile(); err != nil || !cd.Until.IsZero() {
		t.Fatalf("a released hold must not gate dispatch, got %+v err=%v", cd, err)
	}
}

func TestProbesPassed(t *testing.T) {
	for _, tc := range []struct {
		name string
		res  agent.Result
		want bool
	}{
		{"success", agent.Result{Success: true}, true},
		{"agent failure", agent.Result{ErrorKind: "api_error", ErrorMessage: "boom"}, true},
		{"session setup after the probes", agent.Result{ErrorKind: agent.EnsureSessionErrorKind, ErrorMessage: "x"}, true},
		{"probe failure", agent.Result{ErrorKind: capabilityProbeErrorKind, ErrorMessage: "x"}, false},
		// The generic checks run before the probes, so this proves nothing.
		{"generic preflight failure", agent.Result{ErrorKind: workerPreflightErrorKind, ErrorMessage: "x"}, false},
		{"empty result", agent.Result{}, false},
	} {
		if got := probesPassed(tc.res); got != tc.want {
			t.Errorf("%s: probesPassed = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// The probe hold merges into getCooldownFile, but must never shorten a longer
// quota cooldown.
func TestProbeHoldDoesNotShortenALongerCooldown(t *testing.T) {
	f := newFake()
	r := newRunner(t, f, "")
	if err := r.writeProbeHold(probeHoldFile{Failures: 2, Until: now().Add(10 * time.Minute), ArmedAt: now()}); err != nil {
		t.Fatal(err)
	}
	cd, err := r.getCooldownFile()
	if err != nil || cd.Reason != cooldownReasonProbeDown {
		t.Fatalf("an active hold must read as a probe-down cooldown, got %+v err=%v", cd, err)
	}
	if err := r.writeCooldown(cooldownFile{Until: now().Add(2 * time.Hour), Scope: agent.RateLimitScopeWeekly}); err != nil {
		t.Fatal(err)
	}
	cd, err = r.getCooldownFile()
	if err != nil || cd.Reason == cooldownReasonProbeDown || !cd.Until.Equal(now().Add(2*time.Hour)) {
		t.Fatalf("the longer quota cooldown must win, got %+v err=%v", cd, err)
	}
}

// A corrupt record must stop dispatch rather than silently un-park.
func TestCorruptProbeHoldIsAnError(t *testing.T) {
	f := newFake()
	r := newRunner(t, f, "")
	if err := os.WriteFile(r.probeHoldPath(), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := r.getCooldownFile(); err == nil {
		t.Fatal("a corrupt probe-hold.json must be an error")
	} else if !strings.Contains(err.Error(), "probe-hold.json") {
		t.Errorf("error must name the file, got %v", err)
	}
}
