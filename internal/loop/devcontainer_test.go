package loop

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/config"
)

// devcontainerRunner builds a hermetic Runner whose devcontainer-in-git answer
// is canned via the DevcontainerInGit hook (so no clone cache or forge is
// touched) and whose clock is a mutable pointer the caller advances to step the
// throttle interval.
func devcontainerRunner(t *testing.T, toggle bool, inGit bool, gitErr error) (*Runner, *recordedNotifier, *time.Time) {
	t.Helper()
	root := t.TempDir()
	n := &recordedNotifier{}
	clk := time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC)
	r := &Runner{
		Repo: &config.Repo{Name: "acme", Config: &config.Config{
			HeadBranch:   "main",
			Devcontainer: toggle,
		}},
		IssuesDir: filepath.Join(root, "issues"),
		Notifier:  n,
		Now:       func() time.Time { return clk },
		DevcontainerInGit: func(_ context.Context) (bool, error) {
			return inGit, gitErr
		},
	}
	return r, n, &clk
}

// The file is present in git while the toggle is off: notify exactly once, and
// stay quiet on later ticks even after the throttle interval elapses.
func TestDevcontainerActivationNotifiesOnce(t *testing.T) {
	ctx := context.Background()
	r, n, clk := devcontainerRunner(t, false, true, nil)

	for i := range 3 {
		if err := r.reconcileDevcontainerActivation(ctx); err != nil {
			t.Fatalf("tick %d: %v", i, err)
		}
		*clk = clk.Add(2 * time.Hour) // step past the throttle so the lookup re-runs
	}
	calls := n.snapshot()
	if len(calls) != 1 {
		t.Fatalf("Notify call count = %d, want 1; calls=%+v", len(calls), calls)
	}
	if !strings.Contains(calls[0].title, "acme") || !strings.Contains(calls[0].body, devcontainerConfigPath) {
		t.Errorf("notification did not name the repo/file: %+v", calls[0])
	}
}

// Within the throttle interval the git-backed lookup does not re-run, so a
// second tick shortly after the first is a no-op.
func TestDevcontainerActivationThrottled(t *testing.T) {
	ctx := context.Background()
	calls := 0
	r, _, clk := devcontainerRunner(t, false, true, nil)
	r.DevcontainerInGit = func(_ context.Context) (bool, error) { calls++; return true, nil }

	if err := r.reconcileDevcontainerActivation(ctx); err != nil {
		t.Fatal(err)
	}
	*clk = clk.Add(5 * time.Minute) // still inside the interval
	if err := r.reconcileDevcontainerActivation(ctx); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("git lookup ran %d times within the throttle interval, want 1", calls)
	}
}

// Toggle on: the file is already being used, so no warning fires (and no
// git-backed lookup happens at all).
func TestDevcontainerActivationSilentWhenToggleOn(t *testing.T) {
	ctx := context.Background()
	r, n, _ := devcontainerRunner(t, true, true, nil)
	looked := false
	r.DevcontainerInGit = func(_ context.Context) (bool, error) { looked = true; return true, nil }
	if err := r.reconcileDevcontainerActivation(ctx); err != nil {
		t.Fatal(err)
	}
	if looked {
		t.Error("git lookup should be skipped when the toggle is on")
	}
	if calls := n.snapshot(); len(calls) != 0 {
		t.Fatalf("expected no notification, got %+v", calls)
	}
}

// No devcontainer file in git: nothing to warn about.
func TestDevcontainerActivationSilentWhenAbsent(t *testing.T) {
	ctx := context.Background()
	r, n, _ := devcontainerRunner(t, false, false, nil)
	if err := r.reconcileDevcontainerActivation(ctx); err != nil {
		t.Fatal(err)
	}
	if calls := n.snapshot(); len(calls) != 0 {
		t.Fatalf("expected no notification, got %+v", calls)
	}
}

// A lookup failure (fetch outage, mirror lag) must never produce a false
// "activation pending" warning; the tick skips and retries next time without
// consuming the throttle interval.
func TestDevcontainerActivationSkipsOnError(t *testing.T) {
	ctx := context.Background()
	r, n, _ := devcontainerRunner(t, false, false, errors.New("git boom"))
	if err := r.reconcileDevcontainerActivation(ctx); err != nil {
		t.Fatalf("a transient lookup error must not fail the tick: %v", err)
	}
	if calls := n.snapshot(); len(calls) != 0 {
		t.Fatalf("expected no notification on lookup error, got %+v", calls)
	}
	// The failed check left no throttle mark, so the next tick retries and can
	// now succeed.
	r.DevcontainerInGit = func(_ context.Context) (bool, error) { return true, nil }
	if err := r.reconcileDevcontainerActivation(ctx); err != nil {
		t.Fatal(err)
	}
	if calls := n.snapshot(); len(calls) != 1 {
		t.Fatalf("expected one notification after the error cleared, got %+v", calls)
	}
}

// After the mismatch is announced, the file disappearing clears the mark so a
// later re-add notifies again.
func TestDevcontainerActivationReArmsAfterFileRemoved(t *testing.T) {
	ctx := context.Background()
	r, n, clk := devcontainerRunner(t, false, true, nil)
	if err := r.reconcileDevcontainerActivation(ctx); err != nil {
		t.Fatal(err)
	}
	// File disappears: mark is cleared.
	*clk = clk.Add(2 * time.Hour)
	r.DevcontainerInGit = func(_ context.Context) (bool, error) { return false, nil }
	if err := r.reconcileDevcontainerActivation(ctx); err != nil {
		t.Fatal(err)
	}
	// File comes back: notify again.
	*clk = clk.Add(2 * time.Hour)
	r.DevcontainerInGit = func(_ context.Context) (bool, error) { return true, nil }
	if err := r.reconcileDevcontainerActivation(ctx); err != nil {
		t.Fatal(err)
	}
	if calls := n.snapshot(); len(calls) != 2 {
		t.Fatalf("Notify call count = %d, want 2; calls=%+v", len(calls), calls)
	}
}

// Turning the toggle on after a warning clears the mark, so turning it back off
// with the file still present re-notifies.
func TestDevcontainerActivationReArmsAfterToggleCycled(t *testing.T) {
	ctx := context.Background()
	r, n, clk := devcontainerRunner(t, false, true, nil)
	if err := r.reconcileDevcontainerActivation(ctx); err != nil {
		t.Fatal(err)
	}
	r.Repo.Config.Devcontainer = true
	if err := r.reconcileDevcontainerActivation(ctx); err != nil {
		t.Fatal(err)
	}
	*clk = clk.Add(2 * time.Hour)
	r.Repo.Config.Devcontainer = false
	if err := r.reconcileDevcontainerActivation(ctx); err != nil {
		t.Fatal(err)
	}
	if calls := n.snapshot(); len(calls) != 2 {
		t.Fatalf("Notify call count = %d, want 2; calls=%+v", len(calls), calls)
	}
}
