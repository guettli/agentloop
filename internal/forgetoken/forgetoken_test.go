package forgetoken

import (
	"testing"
	"time"
)

var base = time.Date(2026, 8, 10, 12, 0, 0, 0, time.UTC)

func TestNoteFailureTransition(t *testing.T) {
	tr := New()

	// First failure crosses reachable→unauthorized: report it.
	if !tr.NoteFailure("agentloop", "https://github.com/x/y", time.Time{}, base) {
		t.Fatal("first NoteFailure must report the reachable→unauthorized transition")
	}
	// Subsequent failures within the same outage stay quiet.
	if tr.NoteFailure("agentloop", "https://github.com/x/y", time.Time{}, base.Add(time.Minute)) {
		t.Fatal("repeated NoteFailure must not re-report; one line per outage")
	}

	snap := tr.Snapshot()
	if len(snap) != 1 || !snap[0].Unauthorized {
		t.Fatalf("snapshot = %+v, want one unauthorized entry", snap)
	}
}

func TestNoteOKRecovery(t *testing.T) {
	tr := New()
	tr.NoteFailure("agentloop", "repo", time.Time{}, base)

	// Recovery crosses unauthorized→reachable: report it.
	if !tr.NoteOK("agentloop", "repo", time.Time{}, base.Add(time.Hour)) {
		t.Fatal("NoteOK after a failure must report recovery")
	}
	// A steady-state healthy loop stays quiet.
	if tr.NoteOK("agentloop", "repo", time.Time{}, base.Add(2*time.Hour)) {
		t.Fatal("NoteOK on an already-healthy loop must not report recovery")
	}
	if snap := tr.Snapshot(); len(snap) != 1 || snap[0].Unauthorized {
		t.Fatalf("snapshot = %+v, want one reachable entry", snap)
	}
}

func TestExpiryCarriedForwardAcrossFailure(t *testing.T) {
	tr := New()
	exp := base.Add(3 * 24 * time.Hour)
	// A healthy call learned the expiry from the response header.
	tr.NoteOK("agentloop", "repo", exp, base)
	// The token is then revoked; the 401 response carries no expiry header,
	// but the last-known expiry must survive so the banner can still show it.
	tr.NoteFailure("agentloop", "repo", time.Time{}, base.Add(time.Minute))
	if got := tr.Snapshot()[0].ExpiresAt; !got.Equal(exp) {
		t.Fatalf("ExpiresAt = %v, want carried-forward %v", got, exp)
	}
}

func TestSnapshotSortedByLoop(t *testing.T) {
	tr := New()
	tr.NoteOK("zeta", "r", time.Time{}, base)
	tr.NoteOK("alpha", "r", time.Time{}, base)
	tr.NoteFailure("mu", "r", time.Time{}, base)
	snap := tr.Snapshot()
	got := []string{snap[0].Loop, snap[1].Loop, snap[2].Loop}
	want := []string{"alpha", "mu", "zeta"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("snapshot order = %v, want %v", got, want)
		}
	}
}

func TestNilTrackerSafe(t *testing.T) {
	var tr *Tracker
	if tr.NoteFailure("l", "r", time.Time{}, base) {
		t.Fatal("nil tracker NoteFailure must be a no-op returning false")
	}
	if tr.NoteOK("l", "r", time.Time{}, base) {
		t.Fatal("nil tracker NoteOK must be a no-op returning false")
	}
	if tr.Snapshot() != nil {
		t.Fatal("nil tracker Snapshot must return nil")
	}
	tr.ClearLoop("l") // must not panic
}
