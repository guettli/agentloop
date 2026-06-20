package loop

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"testing"

	"github.com/guettli/agentloop/internal/tracker"
)

// TestEnsureCloneCacheMirrorLag verifies that when the tracker reports a head
// SHA the local clone does not contain, ensureCloneCache returns errMirrorLag,
// the error is memoised for the rest of the tick, and the agent is not
// dispatched (the issue keeps its InputLabel for a later tick to retry).
func TestEnsureCloneCacheMirrorLag(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan")
	// Forge advertises a HEAD SHA that does not exist in the file:// origin.
	f.branchHeadSHA["main"] = "deadbeef00000000000000000000000000000000"

	r := newRunner(t, f, stub(t, "sleep 0.5"))
	// Override the test default so the mirror-lag check actually fires:
	// production-shaped behaviour, with the real HasCommit consulting git.
	r.HasCommit = nil

	logs := captureLog(t)
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	// The issue stays in its input state — no label move, no dispatch.
	if got := labelsOf(f, 1); !contains(got, "loop/plan") || contains(got, "loop/plan-in-process") {
		t.Fatalf("issue must not advance on mirror lag: %v", got)
	}

	// The tick logs the mirror-lag diagnostic so the operator can see it.
	if !strings.Contains(logs.String(), "mirror lag") {
		t.Fatalf("expected 'mirror lag' diagnostic in log, got %q", logs.String())
	}
}

// TestEnsureCloneCacheBranchHeadSHAErrorSkipsCheck verifies a transient
// tracker error (e.g. forge rate-limit) on BranchHeadSHA does not break the
// tick: the clone is still refreshed and the mirror-lag check is skipped with
// a warning, so the loop degrades to its pre-#449 behaviour rather than
// failing closed when the forge is briefly unavailable.
func TestEnsureCloneCacheBranchHeadSHAErrorSkipsCheck(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan")
	f.branchHeadSHAErr = errors.New("branch head probe failed")

	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	r.HasCommit = nil

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	// Tracker error must not prevent dispatch — the loop falls back to the
	// pre-check behaviour.
	if got := labelsOf(f, 1); !contains(got, "loop/plan-in-process") {
		t.Fatalf("issue must still advance when BranchHeadSHA errs: %v", got)
	}
}

// TestEnsureCloneCacheMatchingSHADispatches verifies the positive path: when
// the tracker's reported HEAD matches what fetch put in the local cache,
// dispatch proceeds normally.
func TestEnsureCloneCacheMatchingSHADispatches(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan")

	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	// Use the real HasCommit so the check is end-to-end.
	r.HasCommit = nil
	// Wire the tracker to advertise the origin's actual HEAD as the head SHA.
	f.branchHeadSHA["main"] = originHeadSHA(t, r.Loop.Config.RepoURL)

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/plan-in-process") {
		t.Fatalf("matching SHA must let the agent start: %v", got)
	}
}

// TestVerifyCloneAtSHAEmptySHASkips verifies that an empty expected SHA is a
// no-op: trackers that have not implemented BranchHeadSHA (or returned the
// zero value) must not be treated as "mirror lag".
func TestVerifyCloneAtSHAEmptySHASkips(t *testing.T) {
	r := &Runner{HasCommit: func(context.Context, string, string) (bool, error) {
		t.Fatal("HasCommit must not be called for empty SHA")
		return false, nil
	}}
	if err := r.verifyCloneAtSHA(context.Background(), "https://forge.example/o/r", "main", "/tmp", ""); err != nil {
		t.Fatalf("empty SHA must not error: %v", err)
	}
}

// TestErrMirrorLagMessage pins the human-readable error shape so a future
// log grep ("mirror lag") keeps matching.
func TestErrMirrorLagMessage(t *testing.T) {
	e := &errMirrorLag{
		RepoURL:  "https://codeberg.org/g/sharedinbox",
		Branch:   "main",
		Expected: "b3bee14",
		CloneDir: "/var/lib/agentloop/loops/sharedinbox/clone-cache",
	}
	msg := e.Error()
	for _, want := range []string{"mirror lag", "b3bee14", "sharedinbox", "main"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("error message %q missing %q", msg, want)
		}
	}
	if !isMirrorLag(e) {
		t.Fatal("isMirrorLag(*errMirrorLag) = false")
	}
	// Wrapped sentinel still detected via errors.As.
	wrapped := wrap(e)
	if !isMirrorLag(wrapped) {
		t.Fatal("isMirrorLag(wrapped) = false")
	}
}

// wrap returns err inside an unexported wrapper to exercise isMirrorLag's
// errors.As path.
func wrap(err error) error { return &wrappedErr{err} }

type wrappedErr struct{ err error }

func (w *wrappedErr) Error() string { return "wrapped: " + w.err.Error() }
func (w *wrappedErr) Unwrap() error { return w.err }

// originHeadSHA returns the HEAD SHA of the bare/working git repo at dir.
// Used by the positive-path test to make the synthetic tracker's branch SHA
// agree with what the local clone actually fetched.
func originHeadSHA(t *testing.T, dir string) string {
	t.Helper()
	cmd := exec.Command("git", "-C", dir, "rev-parse", "HEAD")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("rev-parse: %v", err)
	}
	return strings.TrimSpace(string(out))
}

// Sanity check that the fake tracker still implements the interface after the
// BranchHeadSHA addition.
var _ tracker.Tracker = (*fakeTracker)(nil)
