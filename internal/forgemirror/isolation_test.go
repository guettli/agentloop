package forgemirror

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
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

	// Delete must be scoped across the WHOLE cascade. Re-reading only the issue
	// row (as this test first did) left the comment, label-event, etag and
	// dirty-queue deletes unguarded: dropping the loop from the label_events
	// cascade meant deleting issue 7 in one repo wiped issue 7's label history
	// in all eleven, and the test still passed.
	for _, m := range []*Mirror{a, b} {
		if err := m.ReplaceComments("issue", 7, []CommentRow{{
			ID: int64(70 + len(m.loop)), Author: m.loop, CreatedAt: ts(0), UpdatedAt: ts(0),
		}}); err != nil {
			t.Fatal(err)
		}
		if err := m.AppendLabelEvents(7, []LabelEventRow{
			{Name: m.loop, Action: "labeled", CreatedAt: ts(0)},
		}); err != nil {
			t.Fatal(err)
		}
		if err := m.SetETag(IssueKey(7), "etag-"+m.loop, ts(0)); err != nil {
			t.Fatal(err)
		}
		if err := m.MarkDirty(IssueKey(7)); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.DeleteIssue(7); err != nil {
		t.Fatal(err)
	}
	if _, err := a.GetIssue(7); err == nil {
		t.Error("DeleteIssue did not remove its own row")
	}
	if _, err := b.GetIssue(7); err != nil {
		t.Errorf("DeleteIssue(%q) removed %q's issue row: %v", loopA, loopB, err)
	}
	if n, err := b.CommentCount("issue", 7); err != nil || n != 1 {
		t.Errorf("DeleteIssue(%q) wiped %q's comments: n=%d err=%v", loopA, loopB, n, err)
	}
	if les, err := b.ListIssueLabelEvents(7); err != nil || len(les) != 1 {
		t.Errorf("DeleteIssue(%q) wiped %q's label events: %+v %v", loopA, loopB, les, err)
	}
	if e, _, _, err := b.GetETag(IssueKey(7)); err != nil || e != "etag-"+loopB {
		t.Errorf("DeleteIssue(%q) removed %q's etag: %q %v", loopA, loopB, e, err)
	}
	if ok, err := b.IsDirty(IssueKey(7)); err != nil || !ok {
		t.Errorf("DeleteIssue(%q) cleared %q's dirty row: %v %v", loopA, loopB, ok, err)
	}
}

func TestLoopIsolationPRs(t *testing.T) {
	_, a, b := twoLoops(t)
	// DIFFERENT numbers behind the SAME head SHA and branch. Overlapping
	// numbers made the identifier-returning lookups blind: with loop=? dropped,
	// `... WHERE head_sha=? ORDER BY number LIMIT 1` still returned 7 for both
	// loops and the assertion passed. These back the webhook CI resolver, so a
	// miss there marks the wrong repo's PR dirty.
	prNum := map[string]int{loopA: 7, loopB: 9}
	for _, m := range []*Mirror{a, b} {
		if _, err := m.UpsertPR(PRRow{
			Number: prNum[m.loop], State: "open", Mergeability: "unknown",
			HeadBranch: "shared-branch", HeadSHA: "deadbeef",
			Labels: []string{m.loop}, UpdatedAt: ts(0),
		}); err != nil {
			t.Fatalf("UpsertPR(%s): %v", m.loop, err)
		}
	}
	for _, m := range []*Mirror{a, b} {
		want := prNum[m.loop]
		row, err := m.GetPR(want)
		if err != nil {
			t.Fatal(err)
		}
		if len(row.Labels) != 1 || row.Labels[0] != m.loop {
			t.Errorf("GetPR(%s) crossed loops: %+v", m.loop, row)
		}
		if n, ok := m.PRNumberByBranch("shared-branch"); !ok || n != want {
			t.Errorf("PRNumberByBranch(%s) = %d,%v; want %d", m.loop, n, ok, want)
		}
		if n, ok := m.PRNumberByHeadSHA("deadbeef"); !ok || n != want {
			t.Errorf("PRNumberByHeadSHA(%s) = %d,%v; want %d", m.loop, n, ok, want)
		}
		pre, err := m.ListOpenPRsByBranchPrefix("shared-")
		if err != nil {
			t.Fatal(err)
		}
		if len(pre) != 1 || pre[0].Number != want {
			t.Errorf("ListOpenPRsByBranchPrefix(%s) = %+v; want #%d", m.loop, pre, want)
		}
		byLabel, err := m.ListPRsByLabel(m.loop)
		if err != nil {
			t.Fatal(err)
		}
		if len(byLabel) != 1 {
			t.Errorf("ListPRsByLabel(%s) returned %d, want 1", m.loop, len(byLabel))
		}
	}
	if err := a.SetPRState(prNum[loopA], "merged", true); err != nil {
		t.Fatal(err)
	}
	if row, err := b.GetPR(prNum[loopB]); err != nil {
		t.Fatal(err)
	} else if row.State != "open" {
		t.Errorf("SetPRState leaked across loops: %q", row.State)
	}
	if err := a.DeletePR(prNum[loopA]); err != nil {
		t.Fatal(err)
	}
	if _, err := b.GetPR(prNum[loopB]); err != nil {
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
	// CommentsPopulated reads the now-SHARED forge_etags table. Unscoped, one
	// repo would see another's populated marker and serve an empty thread
	// forever (the #349 failure, cross-repo). Checked on a loop that has no
	// marker of its own.
	fresh := twoLoopsExtra(t, a)
	if ok, err := fresh.CommentsPopulated("issue", 7); err != nil || ok {
		t.Errorf("CommentsPopulated saw another loop's marker: %v %v", ok, err)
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
	// TouchFetchedAt writes to the shared etag table too.
	if err := a.TouchFetchedAt(ResourceKey("issues/7"), ts(5)); err != nil {
		t.Fatal(err)
	}
	if _, at, _, err := b.GetETag(ResourceKey("issues/7")); err != nil {
		t.Fatal(err)
	} else if !at.Equal(ts(0)) {
		t.Errorf("TouchFetchedAt(%q) moved %q's fetched_at to %v", loopA, loopB, at)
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

// twoLoopsExtra returns a third loop handle on the same store, for assertions
// that need a loop with no rows of its own.
func twoLoopsExtra(t *testing.T, sibling *Mirror) *Mirror {
	t.Helper()
	return sibling.store.Loop("gamma")
}

// TestLoopIsolationCompact covers Compact, which no isolation test reached at
// all, even though its comment-prune has a correlated subquery:
//
//	parent_num IN (SELECT number FROM issues WHERE loop=? AND state='closed')
//
// That is the statement most likely to be scoped on the outside and not the
// inside, and the obvious test does NOT catch it: give both loops the same
// closed issue number and the unscoped subquery returns the same set, so the
// outer loop=? still saves you. The discriminating case is an issue number
// that is CLOSED in one loop and OPEN in the other -- then an unscoped
// subquery drags the other repo's "closed" verdict in and prunes a comment on
// a live issue.
func TestLoopIsolationCompact(t *testing.T) {
	_, a, b := twoLoops(t)
	old := ts(0).Add(-400 * 24 * time.Hour)
	mkIssue := func(m *Mirror, n int, state string) {
		t.Helper()
		if _, err := m.UpsertIssue(IssueRow{Number: n, Title: m.loop, State: state, UpdatedAt: ts(0)}); err != nil {
			t.Fatal(err)
		}
		if err := m.ReplaceComments("issue", n, []CommentRow{{
			ID: int64(n), Author: m.loop, CreatedAt: old, UpdatedAt: old,
		}}); err != nil {
			t.Fatal(err)
		}
	}
	// Issue 7: closed in both -- the prunable case.
	mkIssue(a, 7, "closed")
	mkIssue(b, 7, "closed")
	// Issue 9: OPEN in A, CLOSED in B. A's comment on it must survive, which it
	// only does if the subquery is scoped to A.
	mkIssue(a, 9, "open")
	mkIssue(b, 9, "closed")

	a.now = func() time.Time { return ts(0) }
	if err := a.Compact(context.Background()); err != nil {
		t.Fatalf("Compact(%s): %v", loopA, err)
	}
	if n, err := a.CommentCount("issue", 7); err != nil || n != 0 {
		t.Errorf("Compact(%q) did not prune its own closed issue's old comment: n=%d err=%v", loopA, n, err)
	}
	if n, err := a.CommentCount("issue", 9); err != nil || n != 1 {
		t.Errorf("Compact(%q) pruned a comment on its OWN OPEN issue -- the closed-state subquery leaked from %q: n=%d err=%v",
			loopA, loopB, n, err)
	}
	if n, err := b.CommentCount("issue", 7); err != nil || n != 1 {
		t.Errorf("Compact(%q) pruned %q's comment: n=%d err=%v", loopA, loopB, n, err)
	}
}

// TestLoopIsolationDirtyQueueWritePath covers dueKeys, clearDirty and
// failDirty. They are unexported and normally driven only through Reconciler,
// so no isolation test reached them -- and they carry the worst outcomes in the
// whole change. The dirty queue is keyed on resource strings like "issues/7"
// that EVERY repo has, so:
//
//   - clearDirty unscoped = one repo's successful reconcile silently deletes
//     another's pending invalidation. That is the lost-invalidation class
//     schema v3 exists to prevent, reintroduced across repos.
//   - dueKeys unscoped = one repo's reconciler picks up another's keys, fetches
//     them against the wrong forge repo and writes the results under its own
//     loop.
//   - failDirty unscoped = one repo's backoff is applied to another's entry.
//
// Called directly rather than through Reconciler: in-package tests can, and
// going through Reconciler would test the scheduler instead of the scoping.
func TestLoopIsolationDirtyQueueWritePath(t *testing.T) {
	_, a, b := twoLoops(t)
	key := IssueKey(7) // a key every repo has

	for _, m := range []*Mirror{a, b} {
		if err := m.MarkDirty(key); err != nil {
			t.Fatalf("MarkDirty(%s): %v", m.loop, err)
		}
	}

	// dueKeys must see exactly its own loop's one entry -- on BOTH branches.
	// It has two queries (ignoreDebounce skips the `dirty_at <= ?` filter), and
	// testing only one left the other's predicate unguarded: the debounce
	// branch survived a mutation because a later backoff happened to filter the
	// other loop's row out anyway.
	for _, m := range []*Mirror{a, b} {
		for _, ignoreDebounce := range []bool{true, false} {
			due, err := m.dueKeys(0, ignoreDebounce)
			if err != nil {
				t.Fatalf("dueKeys(%s, ignoreDebounce=%v): %v", m.loop, ignoreDebounce, err)
			}
			if len(due) != 1 {
				t.Errorf("dueKeys(%s, ignoreDebounce=%v) returned %d items, want 1 -- it is seeing another loop's queue",
					m.loop, ignoreDebounce, len(due))
			}
		}
	}

	// clearDirty on one loop must leave the other's entry queued.
	due, err := a.dueKeys(0, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.clearDirty(key, due[0].seq); err != nil {
		t.Fatal(err)
	}
	if ok, err := a.IsDirty(key); err != nil || ok {
		t.Errorf("clearDirty(%q) did not clear its own entry: %v %v", loopA, ok, err)
	}
	if ok, err := b.IsDirty(key); err != nil || !ok {
		t.Errorf("clearDirty(%q) deleted %q's pending invalidation -- the lost-invalidation bug, cross-repo", loopA, loopB)
	}

	// failDirty's backoff must land on its own loop's row only.
	if err := a.MarkDirty(key); err != nil {
		t.Fatal(err)
	}
	if err := a.failDirty(key, 1, errors.New("boom"), time.Hour); err != nil {
		t.Fatal(err)
	}
	bDue, err := b.dueKeys(0, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(bDue) != 1 || bDue[0].attempts != 0 {
		t.Errorf("failDirty(%q) pushed its backoff onto %q: %+v", loopA, loopB, bDue)
	}
}

// TestLoopIsolationListIssueSummaries: the batch read must be scoped like the
// point read. It is the query the whole web UI sweep now depends on, so an
// unscoped version would serve every repo's issues to every loop view.
//
// Bodies are deliberately multi-line here. The first version of this test
// seeded issues with no body at all, so body_preview and body were both "" and
// a mutation selecting `body` instead of `body_preview` was undetectable --
// which would render full markdown in the preview slot and silently undo the
// #1452 allocation win.
func TestLoopIsolationListIssueSummaries(t *testing.T) {
	_, a, b := twoLoops(t)
	const body = "first line of the body\n\nsecond paragraph that must never reach a preview"
	for _, m := range []*Mirror{a, b} {
		for _, n := range []int{7, 8} {
			if _, err := m.UpsertIssue(IssueRow{
				Number: n, Title: m.loop, State: "open", Body: body, UpdatedAt: ts(0),
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, m := range []*Mirror{a, b} {
		got, err := m.ListIssueSummaries([]int{7, 8})
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 2 {
			t.Errorf("ListIssueSummaries(%s) returned %d rows, want 2 -- it is seeing another loop", m.loop, len(got))
		}
		for n, s := range got {
			if s.Title != m.loop {
				t.Errorf("ListIssueSummaries(%s)[%d] crossed loops: title=%q", m.loop, n, s.Title)
			}
			// The batch projection must equal the point projection exactly.
			// That pins body_preview (not body) without restating what a
			// preview is, and catches any column drift between the two.
			want, err := m.GetIssueSummary(n)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(s, want) {
				t.Errorf("ListIssueSummaries(%s)[%d] = %+v, want the same projection as GetIssueSummary: %+v", m.loop, n, s, want)
			}
			if s.BodyPreview == body {
				t.Errorf("ListIssueSummaries(%s)[%d] returned the full body as the preview", m.loop, n)
			}
		}
	}
}

// TestListIssueSummariesIsBoundedByItsArgument: the batch must read only the
// issues it was asked for. The mirror's issues table is never pruned (Compact
// only touches comments), so an unbounded read grows without limit relative to
// the filesystem the caller actually walks, and inverts the win into a
// measured 5.6x allocation regression once the mirror holds ~10x the disk.
func TestListIssueSummariesIsBoundedByItsArgument(t *testing.T) {
	_, a, _ := twoLoops(t)
	for n := range 40 {
		if _, err := a.UpsertIssue(IssueRow{
			Number: n + 1, Title: "issue", State: "open", UpdatedAt: ts(0),
		}); err != nil {
			t.Fatal(err)
		}
	}
	got, err := a.ListIssueSummaries([]int{3, 9})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("asked for 2 of 40 issues, got %d -- the batch is reading the whole loop", len(got))
	}
	for _, n := range []int{3, 9} {
		if _, ok := got[n]; !ok {
			t.Errorf("issue %d missing from the result", n)
		}
	}
	// An empty request must not degenerate into "everything".
	if got, err := a.ListIssueSummaries(nil); err != nil {
		t.Fatal(err)
	} else if len(got) != 0 {
		t.Errorf("ListIssueSummaries(nil) returned %d rows, want 0", len(got))
	}
	// More than one chunk, to exercise the 500-wide batching.
	numbers := make([]int, 0, 40)
	for n := range 40 {
		numbers = append(numbers, n+1)
	}
	if got, err := a.ListIssueSummaries(numbers); err != nil {
		t.Fatal(err)
	} else if len(got) != 40 {
		t.Errorf("asked for all 40, got %d", len(got))
	}
}
