package forgemirror

import (
	"path/filepath"
	"testing"
	"time"
)

// This is the gate for the one-database-for-all-repos change (issue #1452).
//
// The characteristic bug of that change is not a crash: it is a single missing
// `loop = ?` predicate, which silently serves one repo's rows to another in the
// component behind every UI read. A crash announces itself; this would not. So
// every read path gets exercised with the SAME identifiers present under two
// loops in one database, and asserted to return only its own.
//
// Two loops, deliberately overlapping on every natural key: issue 7, PR 7,
// comment id 7, the same head SHA, the same branch, the same resource key.

const (
	loopA = "alpha"
	loopB = "beta"
)

func twoLoops(t *testing.T) (*Store, *Mirror, *Mirror) {
	t.Helper()
	st, err := OpenStore(filepath.Join(t.TempDir(), "forge.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st, st.Loop(loopA), st.Loop(loopB)
}

func ts(min int) time.Time {
	return time.Date(2026, 10, 4, 12, min, 0, 0, time.UTC)
}

func TestLoopIsolationIssues(t *testing.T) {
	_, a, b := twoLoops(t)
	for _, tc := range []struct {
		m     *Mirror
		title string
		body  string
	}{
		{a, "A title", "A body"},
		{b, "B title", "B body"},
	} {
		if _, err := tc.m.UpsertIssue(IssueRow{
			Number: 7, Title: tc.title, Body: tc.body, State: "open",
			Labels: []string{tc.title}, UpdatedAt: ts(0),
		}); err != nil {
			t.Fatalf("UpsertIssue(%s): %v", tc.m.loop, err)
		}
	}

	got, err := a.GetIssue(7)
	if err != nil {
		t.Fatal(err)
	}
	if got.Title != "A title" || got.Body != "A body" {
		t.Errorf("GetIssue crossed loops: %+v", got)
	}
	sum, err := b.GetIssueSummary(7)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Title != "B title" {
		t.Errorf("GetIssueSummary crossed loops: %+v", sum)
	}

	// List reads must not merge the two loops.
	for _, tc := range []struct {
		m    *Mirror
		want string
	}{{a, "A title"}, {b, "B title"}} {
		rows, err := tc.m.ListIssues(false)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 {
			t.Fatalf("ListIssues(%s) returned %d rows, want 1", tc.m.loop, len(rows))
		}
		if rows[0].Title != tc.want {
			t.Errorf("ListIssues(%s) = %q, want %q", tc.m.loop, rows[0].Title, tc.want)
		}
		byLabel, err := tc.m.ListIssuesByLabel(tc.want, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(byLabel) != 1 {
			t.Errorf("ListIssuesByLabel(%s,%q) returned %d, want 1", tc.m.loop, tc.want, len(byLabel))
		}
	}

	// A write through one loop must not touch the other.
	if err := a.SetIssueBody(7, "A rewritten"); err != nil {
		t.Fatal(err)
	}
	if err := a.SetIssueState(7, "closed"); err != nil {
		t.Fatal(err)
	}
	if err := a.SetIssueLabels(7, []string{"A new"}); err != nil {
		t.Fatal(err)
	}
	other, err := b.GetIssue(7)
	if err != nil {
		t.Fatal(err)
	}
	if other.Body != "B body" || other.State != "open" || len(other.Labels) != 1 || other.Labels[0] != "B title" {
		t.Errorf("writes to %q leaked into %q: %+v", loopA, loopB, other)
	}

	// Delete must be scoped too -- the cascade touches four other tables.
	if err := a.DeleteIssue(7); err != nil {
		t.Fatal(err)
	}
	if _, err := b.GetIssue(7); err != nil {
		t.Errorf("DeleteIssue(%q) removed %q's row too: %v", loopA, loopB, err)
	}
	if _, err := a.GetIssue(7); err == nil {
		t.Errorf("DeleteIssue did not remove its own row")
	}
}

func TestLoopIsolationPRs(t *testing.T) {
	_, a, b := twoLoops(t)
	for _, m := range []*Mirror{a, b} {
		if _, err := m.UpsertPR(PRRow{
			Number: 7, State: "open", Mergeability: "unknown",
			HeadBranch: "shared-branch", HeadSHA: "deadbeef",
			Labels: []string{m.loop}, UpdatedAt: ts(0),
		}); err != nil {
			t.Fatalf("UpsertPR(%s): %v", m.loop, err)
		}
	}
	for _, m := range []*Mirror{a, b} {
		row, err := m.GetPR(7)
		if err != nil {
			t.Fatal(err)
		}
		if len(row.Labels) != 1 || row.Labels[0] != m.loop {
			t.Errorf("GetPR(%s) crossed loops: %+v", m.loop, row)
		}
		// Branch and SHA lookups share their keys across loops by construction.
		if n, ok := m.PRNumberByBranch("shared-branch"); !ok || n != 7 {
			t.Errorf("PRNumberByBranch(%s) = %d,%v", m.loop, n, ok)
		}
		if n, ok := m.PRNumberByHeadSHA("deadbeef"); !ok || n != 7 {
			t.Errorf("PRNumberByHeadSHA(%s) = %d,%v", m.loop, n, ok)
		}
		byLabel, err := m.ListPRsByLabel(m.loop)
		if err != nil {
			t.Fatal(err)
		}
		if len(byLabel) != 1 {
			t.Errorf("ListPRsByLabel(%s) returned %d, want 1", m.loop, len(byLabel))
		}
	}
	if err := a.SetPRState(7, "merged", true); err != nil {
		t.Fatal(err)
	}
	if row, err := b.GetPR(7); err != nil {
		t.Fatal(err)
	} else if row.State != "open" {
		t.Errorf("SetPRState leaked across loops: %q", row.State)
	}
	if err := a.DeletePR(7); err != nil {
		t.Fatal(err)
	}
	if _, err := b.GetPR(7); err != nil {
		t.Errorf("DeletePR(%q) removed %q's row too: %v", loopA, loopB, err)
	}
}

func TestLoopIsolationComments(t *testing.T) {
	_, a, b := twoLoops(t)
	for _, m := range []*Mirror{a, b} {
		if err := m.ReplaceComments("issue", 7, []CommentRow{{
			ID: 7, Author: m.loop, Body: m.loop + " says hi",
			CreatedAt: ts(0), UpdatedAt: ts(0),
		}}); err != nil {
			t.Fatalf("ReplaceComments(%s): %v", m.loop, err)
		}
	}
	for _, m := range []*Mirror{a, b} {
		rows, err := m.ListIssueComments(7)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 {
			t.Fatalf("ListIssueComments(%s) returned %d, want 1", m.loop, len(rows))
		}
		if rows[0].Author != m.loop {
			t.Errorf("ListIssueComments(%s) crossed loops: %+v", m.loop, rows[0])
		}
		if n, err := m.CommentCount("issue", 7); err != nil || n != 1 {
			t.Errorf("CommentCount(%s) = %d, %v; want 1", m.loop, n, err)
		}
		if ok, err := m.CommentsPopulated("issue", 7); err != nil || !ok {
			t.Errorf("CommentsPopulated(%s) = %v, %v", m.loop, ok, err)
		}
	}
	// Replacing one loop's thread must not empty the other's.
	if err := a.ReplaceComments("issue", 7, nil); err != nil {
		t.Fatal(err)
	}
	if n, err := b.CommentCount("issue", 7); err != nil || n != 1 {
		t.Errorf("ReplaceComments(%q, nil) emptied %q: n=%d err=%v", loopA, loopB, n, err)
	}
}

func TestLoopIsolationLabelEvents(t *testing.T) {
	_, a, b := twoLoops(t)
	for _, m := range []*Mirror{a, b} {
		if err := m.AppendLabelEvents(7, []LabelEventRow{
			{Name: m.loop, Action: "labeled", CreatedAt: ts(0)},
		}); err != nil {
			t.Fatalf("AppendLabelEvents(%s): %v", m.loop, err)
		}
	}
	for _, m := range []*Mirror{a, b} {
		rows, err := m.ListIssueLabelEvents(7)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 {
			t.Fatalf("ListIssueLabelEvents(%s) returned %d, want 1", m.loop, len(rows))
		}
		if rows[0].Name != m.loop {
			t.Errorf("ListIssueLabelEvents(%s) crossed loops: %+v", m.loop, rows[0])
		}
		if n, err := m.CountLabelEvents(7); err != nil || n != 1 {
			t.Errorf("CountLabelEvents(%s) = %d, %v; want 1", m.loop, n, err)
		}
	}
}

func TestLoopIsolationCIStatusETagsAndDirtyQueue(t *testing.T) {
	_, a, b := twoLoops(t)

	// CI status, keyed on a SHA both loops happen to share.
	if err := a.SetCIStatus("deadbeef", "main", "success"); err != nil {
		t.Fatal(err)
	}
	if err := b.SetCIStatus("deadbeef", "main", "failure"); err != nil {
		t.Fatal(err)
	}
	if st, ok := a.FreshCIStatus("deadbeef", time.Hour); !ok || st != "success" {
		t.Errorf("FreshCIStatus(%q) = %q,%v; want success", loopA, st, ok)
	}
	if st, ok := b.FreshCIStatus("deadbeef", time.Hour); !ok || st != "failure" {
		t.Errorf("FreshCIStatus(%q) = %q,%v; want failure", loopB, st, ok)
	}

	// ETags, keyed on the same resource string.
	if err := a.SetETag(ResourceKey("issues/7"), "etag-a", ts(0)); err != nil {
		t.Fatal(err)
	}
	if err := b.SetETag(ResourceKey("issues/7"), "etag-b", ts(0)); err != nil {
		t.Fatal(err)
	}
	if e, _, _, err := a.GetETag(ResourceKey("issues/7")); err != nil || e != "etag-a" {
		t.Errorf("GetETag(%q) = %q, %v; want etag-a", loopA, e, err)
	}
	if err := a.DeleteETag(ResourceKey("issues/7")); err != nil {
		t.Fatal(err)
	}
	if e, _, _, err := b.GetETag(ResourceKey("issues/7")); err != nil || e != "etag-b" {
		t.Errorf("DeleteETag(%q) removed %q's etag: %q %v", loopA, loopB, e, err)
	}

	// Dirty queue, same resource key in both loops.
	if err := a.MarkDirty(ResourceKey("issues/7")); err != nil {
		t.Fatal(err)
	}
	if ok, err := a.IsDirty(ResourceKey("issues/7")); err != nil || !ok {
		t.Errorf("IsDirty(%q) = %v, %v", loopA, ok, err)
	}
	if ok, err := b.IsDirty(ResourceKey("issues/7")); err != nil || ok {
		t.Errorf("MarkDirty(%q) leaked into %q: IsDirty = %v", loopA, loopB, ok)
	}
	if d, err := a.DirtyDepth(); err != nil || d != 1 {
		t.Errorf("DirtyDepth(%q) = %d, %v; want 1", loopA, d, err)
	}
	if d, err := b.DirtyDepth(); err != nil || d != 0 {
		t.Errorf("DirtyDepth(%q) = %d, %v; want 0", loopB, d, err)
	}
}
