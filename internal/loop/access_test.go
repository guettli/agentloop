package loop

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/tracker"
)

// fakeForgeAuth records what the preflight reports and lets a test model the
// reachable⇄unauthorized transition the real forgetoken.Tracker computes.
type fakeForgeAuth struct {
	failures      int
	oks           int
	lastExpiry    time.Time
	firstFailure  bool // returned by NoteFailure
	recoveredNext bool // returned by NoteOK
}

func (f *fakeForgeAuth) NoteFailure(_, _ string, expiry, _ time.Time) bool {
	f.failures++
	f.lastExpiry = expiry
	return f.firstFailure
}

func (f *fakeForgeAuth) NoteOK(_, _ string, expiry, _ time.Time) bool {
	f.oks++
	f.lastExpiry = expiry
	return f.recoveredNext
}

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

// TestRunPreflightSkipsAndNotifiesOnForgeAuthFailure covers the issue-#973 fix:
// a 401 from the write-access probe is classified as an auth failure, so the
// tick reports success (no per-tick "loop tick failed"), the forge-auth banner
// is fed, and — on the first failure of an outage — the operator is notified
// exactly once. No labels are touched.
func TestRunPreflightSkipsAndNotifiesOnForgeAuthFailure(t *testing.T) {
	f := newFake()
	f.checkRepoWriteAccessErr = fmt.Errorf("%w", tracker.ErrForgeAuth)
	fa := &fakeForgeAuth{firstFailure: true}
	n := &recordedNotifier{}
	r := newRunner(t, f, "")
	r.ForgeAuth = fa
	r.Notifier = n

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run returned %v; a forge-auth failure must not fail the tick", err)
	}
	if fa.failures != 1 {
		t.Fatalf("ForgeAuth.NoteFailure calls = %d, want 1", fa.failures)
	}
	if len(f.ensured) != 0 {
		t.Fatalf("ensureLabels must not run when the token is unauthorized; ensured = %v", f.ensured)
	}
	calls := n.snapshot()
	if len(calls) != 1 {
		t.Fatalf("supervisor notifications = %d, want exactly 1 on the first failure", len(calls))
	}
	if !strings.Contains(calls[0].title, "forge token unauthorized") {
		t.Fatalf("notification title = %q, want it to mention the unauthorized token", calls[0].title)
	}
}

// TestRunPreflightForgeAuthFailureQuietWhenNotFirst covers the dedupe: a
// continuing outage (NoteFailure reports false) skips the tick without spamming
// a fresh notification every interval.
func TestRunPreflightForgeAuthFailureQuietWhenNotFirst(t *testing.T) {
	f := newFake()
	f.checkRepoWriteAccessErr = fmt.Errorf("%w", tracker.ErrForgeAuth)
	fa := &fakeForgeAuth{firstFailure: false}
	n := &recordedNotifier{}
	r := newRunner(t, f, "")
	r.ForgeAuth = fa
	r.Notifier = n

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run returned %v", err)
	}
	if got := len(n.snapshot()); got != 0 {
		t.Fatalf("supervisor notifications = %d, want 0 on a continuing outage", got)
	}
}

// TestRunPreflightRecordsForgeAuthOKOnSuccess covers the healthy path: a
// successful preflight publishes the reachable state so a prior banner clears.
func TestRunPreflightRecordsForgeAuthOKOnSuccess(t *testing.T) {
	f := newFake()
	fa := &fakeForgeAuth{}
	r := newRunner(t, f, "")
	r.ForgeAuth = fa
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if fa.oks != 1 {
		t.Fatalf("ForgeAuth.NoteOK calls = %d, want 1 on a healthy preflight", fa.oks)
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
