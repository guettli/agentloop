package ratelimits

import (
	"testing"
	"time"
)

func TestNoteAndActive(t *testing.T) {
	now := time.Date(2026, 6, 27, 12, 0, 0, 0, time.UTC)
	tr := New()
	tr.Note(State{
		Loop:         "a",
		Repo:         "https://github.com/x/a",
		Kind:         KindPrimary,
		LimitedUntil: now.Add(5 * time.Minute),
		ObservedAt:   now,
	})
	tr.Note(State{
		Loop:         "b",
		Repo:         "https://github.com/x/b",
		Kind:         KindSecondary,
		LimitedUntil: now.Add(1 * time.Minute),
		ObservedAt:   now,
	})
	got := tr.Active(now)
	if len(got) != 2 {
		t.Fatalf("Active = %d entries, want 2", len(got))
	}
	if got[0].Loop != "a" || got[1].Loop != "b" {
		t.Errorf("Active not sorted by loop: %+v", got)
	}
}

func TestActivePurgesExpired(t *testing.T) {
	now := time.Date(2026, 6, 27, 12, 0, 0, 0, time.UTC)
	tr := New()
	tr.Note(State{Loop: "a", Repo: "r", Kind: KindPrimary, LimitedUntil: now.Add(1 * time.Second), ObservedAt: now})
	tr.Note(State{Loop: "b", Repo: "r", Kind: KindPrimary, LimitedUntil: now.Add(2 * time.Minute), ObservedAt: now})

	got := tr.Active(now.Add(30 * time.Second))
	if len(got) != 1 {
		t.Fatalf("Active = %d entries, want 1 (a should be expired)", len(got))
	}
	if got[0].Loop != "b" {
		t.Errorf("Active kept wrong entry: %+v", got)
	}
}

func TestNoteUpsertKeepsLaterReset(t *testing.T) {
	now := time.Date(2026, 6, 27, 12, 0, 0, 0, time.UTC)
	tr := New()
	tr.Note(State{Loop: "a", Repo: "r", Kind: KindPrimary, LimitedUntil: now.Add(5 * time.Minute), ObservedAt: now})
	// Second hit with an earlier reset — must not shrink the window.
	tr.Note(State{Loop: "a", Repo: "r", Kind: KindPrimary, LimitedUntil: now.Add(1 * time.Minute), ObservedAt: now.Add(10 * time.Second)})

	got := tr.Active(now.Add(20 * time.Second))
	if len(got) != 1 {
		t.Fatalf("Active = %d entries, want 1", len(got))
	}
	if !got[0].LimitedUntil.Equal(now.Add(5 * time.Minute)) {
		t.Errorf("LimitedUntil shrank to %s, want %s", got[0].LimitedUntil, now.Add(5*time.Minute))
	}
	if !got[0].ObservedAt.Equal(now.Add(10 * time.Second)) {
		t.Errorf("ObservedAt = %s, want refreshed to %s", got[0].ObservedAt, now.Add(10*time.Second))
	}
}

func TestClearAndClearLoop(t *testing.T) {
	now := time.Date(2026, 6, 27, 12, 0, 0, 0, time.UTC)
	tr := New()
	tr.Note(State{Loop: "a", Repo: "r1", Kind: KindPrimary, LimitedUntil: now.Add(5 * time.Minute), ObservedAt: now})
	tr.Note(State{Loop: "a", Repo: "r2", Kind: KindSecondary, LimitedUntil: now.Add(5 * time.Minute), ObservedAt: now})
	tr.Note(State{Loop: "b", Repo: "r3", Kind: KindPrimary, LimitedUntil: now.Add(5 * time.Minute), ObservedAt: now})

	tr.Clear("a", "r1", KindPrimary)
	if len(tr.Active(now)) != 2 {
		t.Fatalf("Active after Clear = %d, want 2", len(tr.Active(now)))
	}
	tr.ClearLoop("a")
	got := tr.Active(now)
	if len(got) != 1 || got[0].Loop != "b" {
		t.Errorf("Active after ClearLoop(a) = %+v, want only loop b", got)
	}
}

func TestActiveUnknownLimitGrace(t *testing.T) {
	now := time.Date(2026, 6, 27, 12, 0, 0, 0, time.UTC)
	tr := New()
	// No LimitedUntil set; should hold past the grace window then drop.
	tr.Note(State{Loop: "a", Repo: "r", Kind: KindUnknown, ObservedAt: now})
	if len(tr.Active(now.Add(30*time.Second))) != 1 {
		t.Error("entry without LimitedUntil expired too soon")
	}
	if got := tr.Active(now.Add(2 * time.Minute)); len(got) != 0 {
		t.Errorf("entry without LimitedUntil = %+v, want purged after grace", got)
	}
}

func TestNilTrackerSafe(t *testing.T) {
	var tr *Tracker
	tr.Note(State{Loop: "a"})
	tr.Clear("a", "r", KindPrimary)
	tr.ClearLoop("a")
	if got := tr.Active(time.Now()); got != nil {
		t.Errorf("Active on nil tracker = %v, want nil", got)
	}
}
