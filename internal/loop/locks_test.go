package loop

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/guettli/agentloop/internal/lock"
)

func TestMetaDirNumber(t *testing.T) {
	cases := map[string]struct {
		n  int
		ok bool
	}{
		"1.meta":     {1, true},
		"42.meta":    {42, true},
		"1":          {0, false}, // clone dir, not meta
		"x.meta":     {0, false},
		"1.meta.bak": {0, false},
		"meta":       {0, false},
	}
	for name, want := range cases {
		n, ok := metaDirNumber(name)
		if n != want.n || ok != want.ok {
			t.Errorf("metaDirNumber(%q) = (%d, %v), want (%d, %v)", name, n, ok, want.n, want.ok)
		}
	}
}

// TestListLiveLocksFiltersStaleAndNonMeta verifies the enumerator returns only
// live locks, ignoring stale lockfiles, clone directories and the prompt meta.
func TestListLiveLocksFiltersStaleAndNonMeta(t *testing.T) {
	f := newFake()
	r := newRunner(t, f, "")
	if err := os.MkdirAll(r.IssuesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Issue 1: live lock with a prompt recorded.
	if err := lock.Write(r.lockPath(1), liveProc(t)); err != nil {
		t.Fatal(err)
	}
	if err := r.store(1).Set(promptKey, "plan"); err != nil {
		t.Fatal(err)
	}
	// Issue 2: stale lock (PID does not exist) -> not returned.
	if err := lock.Write(r.lockPath(2), lock.Info{PID: 4000000, Match: "node"}); err != nil {
		t.Fatal(err)
	}
	// A clone directory (no .meta suffix) -> ignored.
	if err := os.MkdirAll(filepath.Join(r.IssuesDir, "1"), 0o755); err != nil {
		t.Fatal(err)
	}

	locks, err := r.listLiveLocks()
	if err != nil {
		t.Fatalf("listLiveLocks: %v", err)
	}
	if len(locks) != 1 {
		t.Fatalf("got %d live locks, want 1: %+v", len(locks), locks)
	}
	if locks[0].number != 1 || locks[0].prompt != "plan" {
		t.Fatalf("live lock = %+v, want issue 1 prompt plan", locks[0])
	}
}
