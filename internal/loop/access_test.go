package loop

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/guettli/agentloop/internal/tracker"
)

// TestRunPreflightSkipsEnsureLabelsWhenNoWriteAccess covers the issue-#468 fix:
// when CheckRepoWriteAccess returns an ErrNoWriteAccess-wrapped error the
// rest of the tick (starting with ensureLabels) is skipped, the tick reports
// success (so the daemon does not retry on every wake-up), and no labels are
// touched on the forge — instead of the loop's per-tick log filling with
// misleading "label not found" 404s.
func TestRunPreflightSkipsEnsureLabelsWhenNoWriteAccess(t *testing.T) {
	f := newFake()
	f.checkRepoWriteAccessErr = fmt.Errorf("%w: guettlibot lacks write (push) access to guettli/otelhouse — add it as a collaborator with write",
		tracker.ErrNoWriteAccess)
	r := newRunner(t, f, "")
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run returned %v; missing-access must not fail the tick (it logs and short-circuits)", err)
	}
	if f.checkRepoWriteAccessCalls != 1 {
		t.Fatalf("CheckRepoWriteAccess calls = %d, want 1", f.checkRepoWriteAccessCalls)
	}
	if len(f.ensured) != 0 {
		t.Fatalf("ensureLabels must not run when write access is missing; ensured = %v", f.ensured)
	}
}

// TestRunPreflightAllowsEnsureLabelsWhenWriteAccess covers the happy path:
// a nil preflight verdict lets the tick proceed and labels are ensured.
func TestRunPreflightAllowsEnsureLabelsWhenWriteAccess(t *testing.T) {
	f := newFake()
	r := newRunner(t, f, "")
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if f.checkRepoWriteAccessCalls != 1 {
		t.Fatalf("CheckRepoWriteAccess calls = %d, want 1", f.checkRepoWriteAccessCalls)
	}
	if !f.ensured[SupervisorLabel] {
		t.Fatalf("supervisor label should be ensured when write access is present")
	}
}

// TestRunPreflightSurfacesTransientProbeError covers the third state: a probe
// failure that is NOT ErrNoWriteAccess (e.g. a transient network blip) is
// returned as an error so the daemon's existing tick-failure path takes over
// and we do not silently mask outages as "no access".
func TestRunPreflightSurfacesTransientProbeError(t *testing.T) {
	f := newFake()
	f.checkRepoWriteAccessErr = errors.New("network blip")
	r := newRunner(t, f, "")
	err := r.Run(context.Background())
	if err == nil {
		t.Fatal("expected a transient probe error to surface")
	}
	if errors.Is(err, tracker.ErrNoWriteAccess) {
		t.Fatalf("transient error misclassified as ErrNoWriteAccess: %v", err)
	}
}
