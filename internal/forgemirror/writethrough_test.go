package forgemirror

import (
	"testing"
	"time"
)

// TestSetIssueLabelsBumpsUpdatedAt covers the invariant that lets daemon.go
// safely skip the reconcile-refetch of a self-authored label change (#630):
// the write-through advances updated_at so downstream caches keyed on it
// (notably the ListIssueLabelEvents sync marker) can tell "since we last
// looked" apart from "unchanged since the pre-mutation snapshot".
func TestSetIssueLabelsBumpsUpdatedAt(t *testing.T) {
	m, now := testMirror(t)
	seed := IssueRow{Number: 1, State: "open", Labels: []string{"old"}, UpdatedAt: time.Unix(1000, 0).UTC()}
	if _, err := m.UpsertIssue(seed); err != nil {
		t.Fatalf("seed: %v", err)
	}
	*now = time.Date(2026, 6, 10, 13, 0, 0, 0, time.UTC)
	if err := m.SetIssueLabels(1, []string{"new"}); err != nil {
		t.Fatalf("SetIssueLabels: %v", err)
	}
	row, err := m.GetIssue(1)
	if err != nil {
		t.Fatalf("GetIssue: %v", err)
	}
	if !row.UpdatedAt.Equal(*now) {
		t.Fatalf("updated_at = %s, want %s (write-through must bump so label-events cache invalidates)", row.UpdatedAt, *now)
	}
	if len(row.Labels) != 1 || row.Labels[0] != "new" {
		t.Fatalf("labels = %v, want [new]", row.Labels)
	}
}

// TestSetIssueBodyBumpsUpdatedAt matches SetIssueLabels: the body write-through
// advances updated_at so a reconcile suppression cannot leave a downstream
// cache pointing at the pre-mutation timestamp.
func TestSetIssueBodyBumpsUpdatedAt(t *testing.T) {
	m, now := testMirror(t)
	if _, err := m.UpsertIssue(IssueRow{Number: 2, State: "open", Body: "old", UpdatedAt: time.Unix(1000, 0).UTC()}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	*now = time.Date(2026, 6, 10, 13, 0, 0, 0, time.UTC)
	if err := m.SetIssueBody(2, "new"); err != nil {
		t.Fatalf("SetIssueBody: %v", err)
	}
	row, err := m.GetIssue(2)
	if err != nil {
		t.Fatalf("GetIssue: %v", err)
	}
	if !row.UpdatedAt.Equal(*now) {
		t.Fatalf("updated_at = %s, want %s", row.UpdatedAt, *now)
	}
	if row.Body != "new" {
		t.Fatalf("body = %q, want %q", row.Body, "new")
	}
}

// TestSetIssueStateBumpsUpdatedAt: state transitions (e.g. CloseIssue's
// write-through) also advance updated_at so the same suppression invariant
// holds for the close path.
func TestSetIssueStateBumpsUpdatedAt(t *testing.T) {
	m, now := testMirror(t)
	if _, err := m.UpsertIssue(IssueRow{Number: 3, State: "open", UpdatedAt: time.Unix(1000, 0).UTC()}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	*now = time.Date(2026, 6, 10, 13, 0, 0, 0, time.UTC)
	if err := m.SetIssueState(3, "closed"); err != nil {
		t.Fatalf("SetIssueState: %v", err)
	}
	row, err := m.GetIssue(3)
	if err != nil {
		t.Fatalf("GetIssue: %v", err)
	}
	if !row.UpdatedAt.Equal(*now) {
		t.Fatalf("updated_at = %s, want %s", row.UpdatedAt, *now)
	}
	if row.State != "closed" {
		t.Fatalf("state = %q, want %q", row.State, "closed")
	}
}
