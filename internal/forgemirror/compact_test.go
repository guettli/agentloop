package forgemirror

import (
	"context"
	"testing"
	"time"
)

func TestCompactPrunesOldClosedIssueComments(t *testing.T) {
	m, clock := testMirror(t)
	now := *clock

	// Closed issue with one old and one recent comment.
	if _, err := m.UpsertIssue(IssueRow{Number: 1, State: "closed", UpdatedAt: now}); err != nil {
		t.Fatalf("upsert closed: %v", err)
	}
	// Open issue with an old comment (must be kept regardless of age).
	if _, err := m.UpsertIssue(IssueRow{Number: 2, State: "open", UpdatedAt: now}); err != nil {
		t.Fatalf("upsert open: %v", err)
	}
	old := now.Add(-commentRetention - 24*time.Hour)
	recent := now.Add(-24 * time.Hour)
	if err := m.ReplaceComments("issue", 1, []CommentRow{
		{ID: 10, Body: "old", CreatedAt: old},
		{ID: 11, Body: "recent", CreatedAt: recent},
	}); err != nil {
		t.Fatalf("seed closed comments: %v", err)
	}
	if err := m.ReplaceComments("issue", 2, []CommentRow{{ID: 20, Body: "old-but-open", CreatedAt: old}}); err != nil {
		t.Fatalf("seed open comments: %v", err)
	}

	if err := m.Compact(context.Background()); err != nil {
		t.Fatalf("Compact: %v", err)
	}

	closed, _ := m.ListIssueComments(1)
	if len(closed) != 1 || closed[0].Body != "recent" {
		t.Fatalf("closed-issue retention wrong: %+v", closed)
	}
	open, _ := m.ListIssueComments(2)
	if len(open) != 1 {
		t.Fatalf("open-issue comment was pruned (must be kept): %+v", open)
	}
}

func TestCompactVacuumSelfLimits(t *testing.T) {
	m, clock := testMirror(t)
	// First Compact vacuums (lastVacuum is zero).
	if err := m.Compact(context.Background()); err != nil {
		t.Fatalf("first compact: %v", err)
	}
	first := m.lastVacuum
	if first.IsZero() {
		t.Fatal("VACUUM did not run on first Compact")
	}
	// A Compact shortly after must NOT vacuum again.
	*clock = (*clock).Add(time.Hour)
	if err := m.Compact(context.Background()); err != nil {
		t.Fatalf("second compact: %v", err)
	}
	if !m.lastVacuum.Equal(first) {
		t.Fatal("VACUUM re-ran within vacuumInterval")
	}
	// Past the interval it vacuums again.
	*clock = (*clock).Add(vacuumInterval + time.Hour)
	if err := m.Compact(context.Background()); err != nil {
		t.Fatalf("third compact: %v", err)
	}
	if m.lastVacuum.Equal(first) {
		t.Fatal("VACUUM did not re-run after vacuumInterval elapsed")
	}
}
