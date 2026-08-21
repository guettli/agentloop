package forgemirror

import (
	"testing"
	"time"
)

// TestSetIssueLabelsKeepsUpdatedAtBumpsFetchedAt pins the corrected invariant
// (issue #1092): the label write-through applies the labels and advances
// fetched_at, but must NOT touch updated_at — that column is the forge's
// authoritative clock the monotonic guard and the reconcile stale-drop compare
// against. Bumping it with the local wall clock poisoned both.
func TestSetIssueLabelsKeepsUpdatedAtBumpsFetchedAt(t *testing.T) {
	m, now := testMirror(t)
	forgeTime := time.Unix(1000, 0).UTC()
	seed := IssueRow{Number: 1, State: "open", Labels: []string{"old"}, UpdatedAt: forgeTime}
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
	if !row.UpdatedAt.Equal(forgeTime) {
		t.Fatalf("updated_at = %s, want %s (write-through must NOT touch the forge clock)", row.UpdatedAt, forgeTime)
	}
	if !row.FetchedAt.Equal(*now) {
		t.Fatalf("fetched_at = %s, want %s (write-through must bump fetched_at)", row.FetchedAt, *now)
	}
	if len(row.Labels) != 1 || row.Labels[0] != "new" {
		t.Fatalf("labels = %v, want [new]", row.Labels)
	}
}

// TestSetIssueBodyKeepsUpdatedAt: the body write-through likewise leaves
// updated_at at the forge value and only advances fetched_at.
func TestSetIssueBodyKeepsUpdatedAt(t *testing.T) {
	m, now := testMirror(t)
	forgeTime := time.Unix(1000, 0).UTC()
	if _, err := m.UpsertIssue(IssueRow{Number: 2, State: "open", Body: "old", UpdatedAt: forgeTime}); err != nil {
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
	if !row.UpdatedAt.Equal(forgeTime) {
		t.Fatalf("updated_at = %s, want %s", row.UpdatedAt, forgeTime)
	}
	if !row.FetchedAt.Equal(*now) {
		t.Fatalf("fetched_at = %s, want %s", row.FetchedAt, *now)
	}
	if row.Body != "new" {
		t.Fatalf("body = %q, want %q", row.Body, "new")
	}
}

// TestSetIssueStateKeepsUpdatedAt: state transitions (e.g. CloseIssue's
// write-through) also leave updated_at at the forge value.
func TestSetIssueStateKeepsUpdatedAt(t *testing.T) {
	m, now := testMirror(t)
	forgeTime := time.Unix(1000, 0).UTC()
	if _, err := m.UpsertIssue(IssueRow{Number: 3, State: "open", UpdatedAt: forgeTime}); err != nil {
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
	if !row.UpdatedAt.Equal(forgeTime) {
		t.Fatalf("updated_at = %s, want %s", row.UpdatedAt, forgeTime)
	}
	if row.State != "closed" {
		t.Fatalf("state = %q, want %q", row.State, "closed")
	}
}

// TestWriteThroughDoesNotPoisonMonotonicGuard is the regression for issue #1092:
// a write-through applied while the mirror clock is far ahead of the forge must
// not block a subsequent authoritative UpsertIssue whose (older, forge) updated_at
// is still newer than the seed. Before the fix the write-through stamped
// updated_at = local now(), so the forge upsert failed excluded.updated_at >
// issues.updated_at and the newer state was rejected — permanently.
func TestWriteThroughDoesNotPoisonMonotonicGuard(t *testing.T) {
	m, now := testMirror(t)
	seedTime := time.Unix(1000, 0).UTC()  // forge updated_at at seed
	forgeNext := time.Unix(2000, 0).UTC() // forge updated_at of the real label change
	localBump := time.Unix(3000, 0).UTC() // local wall clock during write-through (ahead of forge)

	if _, err := m.UpsertIssue(IssueRow{Number: 4, State: "open", Labels: []string{"old"}, UpdatedAt: seedTime}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	*now = localBump
	if err := m.SetIssueLabels(4, []string{"local"}); err != nil {
		t.Fatalf("SetIssueLabels: %v", err)
	}

	// The authoritative reconcile carries the forge's updated_at (forgeNext),
	// which is newer than the seed but older than the local write-through clock.
	written, err := m.UpsertIssue(IssueRow{Number: 4, State: "open", Labels: []string{"forge"}, UpdatedAt: forgeNext})
	if err != nil {
		t.Fatalf("UpsertIssue: %v", err)
	}
	if !written {
		t.Fatal("authoritative UpsertIssue was rejected — updated_at poisoned by write-through")
	}
	row, err := m.GetIssue(4)
	if err != nil {
		t.Fatalf("GetIssue: %v", err)
	}
	if !row.UpdatedAt.Equal(forgeNext) {
		t.Fatalf("updated_at = %s, want %s", row.UpdatedAt, forgeNext)
	}
	if len(row.Labels) != 1 || row.Labels[0] != "forge" {
		t.Fatalf("labels = %v, want [forge]", row.Labels)
	}
}
