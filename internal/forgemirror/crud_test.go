package forgemirror

import (
	"errors"
	"path/filepath"
	"testing"
	"time"
)

// tmpDB returns a path to a fresh mirror file in a temp dir.
func tmpDB(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "forge.db")
}

// liveMirror opens a fresh mirror with the real wall clock, for tests that run
// the Reconciler (whose debounce/due logic needs an advancing clock).
func liveMirror(t *testing.T) *Mirror {
	t.Helper()
	m, err := openTestLoop(tmpDB(t))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	return m
}

// testMirror opens a fresh mirror with a controllable clock.
func testMirror(t *testing.T) (*Mirror, *time.Time) {
	t.Helper()
	m, err := openTestLoop(filepath.Join(t.TempDir(), "forge.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	clock := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)
	now := &clock
	m.now = func() time.Time { return *now }
	return m, now
}

func TestUpsertGetIssue(t *testing.T) {
	m, _ := testMirror(t)
	in := IssueRow{
		Number: 142, Title: "hello", Body: "world", State: "open",
		Author: "alice", HTMLURL: "http://x/142",
		Labels: []string{"loop/code", "urgent"}, UpdatedAt: time.Unix(1000, 0).UTC(),
	}
	if _, err := m.UpsertIssue(in); err != nil {
		t.Fatalf("UpsertIssue: %v", err)
	}
	got, err := m.GetIssue(142)
	if err != nil {
		t.Fatalf("GetIssue: %v", err)
	}
	if got.Title != "hello" || got.State != "open" || got.Author != "alice" {
		t.Fatalf("round-trip mismatch: %+v", got)
	}
	if len(got.Labels) != 2 || got.Labels[0] != "loop/code" {
		t.Fatalf("labels mismatch: %v", got.Labels)
	}
	if got.FetchedAt.IsZero() {
		t.Fatal("fetched_at not stamped")
	}
}

func TestGetIssueNotFound(t *testing.T) {
	m, _ := testMirror(t)
	if _, err := m.GetIssue(999); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetIssue missing: err = %v, want ErrNotFound", err)
	}
}

func TestUpsertIssueUpdatedAtGuard(t *testing.T) {
	m, _ := testMirror(t)
	newer := IssueRow{Number: 1, Title: "new", State: "open", UpdatedAt: time.Unix(2000, 0).UTC()}
	if _, err := m.UpsertIssue(newer); err != nil {
		t.Fatalf("upsert newer: %v", err)
	}
	// An older snapshot must not regress the row.
	older := IssueRow{Number: 1, Title: "old", State: "closed", UpdatedAt: time.Unix(1000, 0).UTC()}
	written, err := m.UpsertIssue(older)
	if err != nil {
		t.Fatalf("upsert older: %v", err)
	}
	if written {
		t.Fatal("older snapshot was written; updated_at guard failed")
	}
	got, _ := m.GetIssue(1)
	if got.Title != "new" || got.State != "open" {
		t.Fatalf("row regressed to stale snapshot: %+v", got)
	}
	// An equal-timestamp snapshot must NOT overwrite (guard is strict `>`): a
	// reconcile that fetched a pre-mutation snapshot (same updated_at) must not
	// clobber a write-through change carrying that same updated_at.
	equal := IssueRow{Number: 1, Title: "equal", State: "open", UpdatedAt: time.Unix(2000, 0).UTC()}
	written, _ = m.UpsertIssue(equal)
	if written {
		t.Fatal("equal-timestamp snapshot was written; want strict `>` so write-throughs are not regressed")
	}
	// A strictly-newer snapshot does write.
	newer2 := IssueRow{Number: 1, Title: "newest", State: "open", UpdatedAt: time.Unix(3000, 0).UTC()}
	if written, _ = m.UpsertIssue(newer2); !written {
		t.Fatal("strictly-newer snapshot was rejected")
	}
}

func TestListIssuesByLabel(t *testing.T) {
	m, _ := testMirror(t)
	_, _ = m.UpsertIssue(IssueRow{Number: 1, State: "open", Labels: []string{"loop/code"}, UpdatedAt: time.Unix(1, 0)})
	_, _ = m.UpsertIssue(IssueRow{Number: 2, State: "closed", Labels: []string{"loop/code"}, UpdatedAt: time.Unix(1, 0)})
	_, _ = m.UpsertIssue(IssueRow{Number: 3, State: "open", Labels: []string{"other"}, UpdatedAt: time.Unix(1, 0)})

	all, err := m.ListIssuesByLabel("loop/code", false)
	if err != nil {
		t.Fatalf("ListIssuesByLabel: %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("want 2 issues with loop/code, got %d", len(all))
	}
	open, _ := m.ListIssuesByLabel("loop/code", true)
	if len(open) != 1 || open[0].Number != 1 {
		t.Fatalf("openOnly filter wrong: %+v", open)
	}
}

func TestUpsertGetPRAndFind(t *testing.T) {
	m, _ := testMirror(t)
	in := PRRow{
		Number: 77, State: "open", Mergeability: "unknown", HeadBranch: "issue-77-fix",
		HeadSHA: "deadbeef", BaseBranch: "main", Labels: []string{"plan"}, UpdatedAt: time.Unix(1, 0),
	}
	if _, err := m.UpsertPR(in); err != nil {
		t.Fatalf("UpsertPR: %v", err)
	}
	got, err := m.GetPR(77)
	if err != nil {
		t.Fatalf("GetPR: %v", err)
	}
	if got.HeadSHA != "deadbeef" || got.Mergeability != "unknown" || got.HeadBranch != "issue-77-fix" {
		t.Fatalf("pr round-trip mismatch: %+v", got)
	}
	found, err := m.ListOpenPRsByBranchPrefix("issue-77-")
	if err != nil {
		t.Fatalf("ListOpenPRsByBranchPrefix: %v", err)
	}
	if len(found) != 1 || found[0].Number != 77 {
		t.Fatalf("prefix find wrong: %+v", found)
	}
	if missing, err := m.ListOpenPRsByBranchPrefix("issue-99-"); err != nil || len(missing) != 0 {
		t.Fatalf("missing prefix: got %+v, %v; want empty", missing, err)
	}
	byLabel, _ := m.ListPRsByLabel("plan")
	if len(byLabel) != 1 {
		t.Fatalf("ListPRsByLabel: want 1, got %d", len(byLabel))
	}
}

func TestReplaceComments(t *testing.T) {
	m, _ := testMirror(t)
	first := []CommentRow{
		{ID: 1, Author: "a", Body: "one", CreatedAt: time.Unix(10, 0)},
		{ID: 2, Author: "b", Body: "two", CreatedAt: time.Unix(20, 0)},
	}
	if err := m.ReplaceComments("issue", 5, first); err != nil {
		t.Fatalf("ReplaceComments: %v", err)
	}
	got, _ := m.ListIssueComments(5)
	if len(got) != 2 || got[0].Body != "one" {
		t.Fatalf("comments mismatch: %+v", got)
	}
	// Replacing with a shorter set must drop the old rows.
	if err := m.ReplaceComments("issue", 5, first[:1]); err != nil {
		t.Fatalf("ReplaceComments shrink: %v", err)
	}
	got, _ = m.ListIssueComments(5)
	if len(got) != 1 {
		t.Fatalf("want 1 after shrink, got %d", len(got))
	}
	// Distinguish "unpopulated" from "zero comments".
	c, _ := m.CommentCount("issue", 5)
	if c != 1 {
		t.Fatalf("CommentCount = %d, want 1", c)
	}
	if c, _ := m.CommentCount("issue", 999); c != 0 {
		t.Fatalf("CommentCount unpopulated = %d, want 0", c)
	}
}

// TestReplaceCommentsKindFlip is the regression guard for the issue↔pr
// kind-flip collision: comments.id is repo-global, but ReplaceComments' DELETE
// is scoped to one (parent_kind, parent_num). GitHub issues and PRs share a
// number space and the same comment endpoint, so the same comment id can
// already be mirrored under the other kind. A bare INSERT hit
// "UNIQUE constraint failed: comments.id" and wedged the dirty queue forever
// (keys observed stuck at >6000 attempts). The write must instead re-parent
// the comment to the current kind.
func TestReplaceCommentsKindFlip(t *testing.T) {
	m, _ := testMirror(t)
	// Object #356 first mirrored as an issue.
	if err := m.ReplaceComments("issue", 356, []CommentRow{
		{ID: 4677302969, Author: "a", Body: "hi", CreatedAt: time.Unix(10, 0)},
	}); err != nil {
		t.Fatalf("seed issue comments: %v", err)
	}
	// Now the same object reconciles as a PR (pulls/356/comments) — the same
	// comment id arrives under parent_kind "pr". This must not collide.
	if err := m.ReplaceComments("pr", 356, []CommentRow{
		{ID: 4677302969, Author: "a", Body: "hi", CreatedAt: time.Unix(10, 0)},
	}); err != nil {
		t.Fatalf("ReplaceComments kind-flip must not fail on UNIQUE id: %v", err)
	}
	// The comment is now served under the PR kind, and no longer double-counted
	// under the issue kind.
	if pr, _ := m.ListPRComments(356); len(pr) != 1 {
		t.Fatalf("want 1 PR comment after re-parent, got %d", len(pr))
	}
	if iss, _ := m.ListIssueComments(356); len(iss) != 0 {
		t.Fatalf("want 0 issue comments after re-parent, got %d", len(iss))
	}
}

// TestCommentsPopulated pins the issue #349 fix: ReplaceComments stamps the
// populated marker so a later read can tell "nothing mirrored yet" (no marker)
// apart from "genuinely zero comments" (marker present, zero rows).
func TestCommentsPopulated(t *testing.T) {
	m, _ := testMirror(t)
	// Untouched key: no marker.
	if pop, err := m.CommentsPopulated("issue", 999); err != nil || pop {
		t.Fatalf("unpopulated: got pop=%v err=%v, want false/nil", pop, err)
	}
	// Populate with one comment: marker set, etag row exists.
	if err := m.ReplaceComments("issue", 5, []CommentRow{
		{ID: 1, Author: "a", Body: "one", CreatedAt: time.Unix(10, 0)},
	}); err != nil {
		t.Fatalf("ReplaceComments: %v", err)
	}
	if pop, err := m.CommentsPopulated("issue", 5); err != nil || !pop {
		t.Fatalf("after populate: got pop=%v err=%v, want true/nil", pop, err)
	}
	if _, _, ok, err := m.GetETag(CommentsKey("issue", 5)); err != nil || !ok {
		t.Fatalf("expected etag marker for issue/5/comments: ok=%v err=%v", ok, err)
	}
	// Populate with zero comments: marker still set, count is zero. This is
	// the case CommentCount alone cannot distinguish from "not mirrored yet".
	if err := m.ReplaceComments("issue", 6, nil); err != nil {
		t.Fatalf("ReplaceComments empty: %v", err)
	}
	if c, _ := m.CommentCount("issue", 6); c != 0 {
		t.Fatalf("CommentCount for empty populate = %d, want 0", c)
	}
	if pop, err := m.CommentsPopulated("issue", 6); err != nil || !pop {
		t.Fatalf("empty populate: got pop=%v err=%v, want true/nil", pop, err)
	}
	// PR parent kind tracks its own marker independently from issues.
	if pop, _ := m.CommentsPopulated("pr", 6); pop {
		t.Fatal("PR/6 leaked populated marker from issue/6")
	}
	if err := m.ReplaceComments("pr", 6, nil); err != nil {
		t.Fatalf("ReplaceComments pr: %v", err)
	}
	if pop, _ := m.CommentsPopulated("pr", 6); !pop {
		t.Fatal("PR/6 marker not set after ReplaceComments")
	}
}

func TestAppendLabelEventsIdempotent(t *testing.T) {
	m, _ := testMirror(t)
	ev := []LabelEventRow{
		{Name: "loop/code", Action: "labeled", CreatedAt: time.Unix(100, 0).UTC()},
		{Name: "loop/code", Action: "unlabeled", CreatedAt: time.Unix(200, 0).UTC()},
	}
	if err := m.AppendLabelEvents(7, ev); err != nil {
		t.Fatalf("AppendLabelEvents: %v", err)
	}
	// Re-appending the same events must not duplicate.
	if err := m.AppendLabelEvents(7, ev); err != nil {
		t.Fatalf("AppendLabelEvents again: %v", err)
	}
	got, _ := m.ListIssueLabelEvents(7)
	if len(got) != 2 {
		t.Fatalf("want 2 label events after idempotent re-append, got %d", len(got))
	}
	if got[0].CreatedAt.After(got[1].CreatedAt) {
		t.Fatal("label events not chronological")
	}
	if n, _ := m.CountLabelEvents(7); n != 2 {
		t.Fatalf("CountLabelEvents = %d, want 2", n)
	}
}

// TestUpsertPRRefreshesWithRealTimestamp pins the merge-gate bug: PR rows must
// carry a real updated_at so a reconcile can refresh mergeability. With a zero
// timestamp the `>` guard would reject every reconcile after the first insert,
// freezing mergeability at "unknown".
func TestUpsertPRRefreshesWithRealTimestamp(t *testing.T) {
	m, _ := testMirror(t)
	// First mirror of a freshly-opened PR: mergeability not yet computed.
	first := PRRow{Number: 7, State: "open", Mergeability: "unknown", HeadSHA: "abc", UpdatedAt: time.Unix(1000, 0).UTC()}
	if w, _ := m.UpsertPR(first); !w {
		t.Fatal("first UpsertPR not written")
	}
	// A later reconcile (forge computed mergeability; newer updated_at) must apply.
	later := PRRow{Number: 7, State: "open", Mergeability: "yes", HeadSHA: "abc", UpdatedAt: time.Unix(2000, 0).UTC()}
	w, err := m.UpsertPR(later)
	if err != nil {
		t.Fatalf("reconcile UpsertPR: %v", err)
	}
	if !w {
		t.Fatal("reconcile with newer updated_at was rejected — mergeability would stay frozen")
	}
	got, _ := m.GetPR(7)
	if got.Mergeability != "yes" {
		t.Fatalf("mergeability did not refresh: %q", got.Mergeability)
	}
}

// TestUpsertPRAuthor pins the author column (guettli/agentloop#1596): a known
// login survives a later write that carries none (the GraphQL batch has no
// author), and is backfilled onto an author-less row even when the updated_at
// guard rejects the rest of the write, since a PR's author never changes.
func TestUpsertPRAuthor(t *testing.T) {
	m, _ := testMirror(t)
	base := PRRow{
		Number: 5, State: "open", Mergeability: "unknown", HeadBranch: "issue-5-x",
		HeadSHA: "aa", UpdatedAt: time.Unix(10, 0),
	}
	if _, err := m.UpsertPR(base); err != nil {
		t.Fatal(err)
	}
	if got, _ := m.GetPR(5); got.Author != "" {
		t.Fatalf("author = %q, want empty for a row written without one", got.Author)
	}
	stale := base
	stale.Author = "alice"
	stale.UpdatedAt = time.Time{} // rejected by the updated_at guard
	if written, err := m.UpsertPR(stale); err != nil || written {
		t.Fatalf("stale upsert: written=%v err=%v, want rejected", written, err)
	}
	if got, _ := m.GetPR(5); got.Author != "alice" {
		t.Fatalf("author = %q, want backfilled alice", got.Author)
	}
	newer := base
	newer.UpdatedAt = time.Unix(20, 0)
	newer.HeadSHA = "bb"
	if _, err := m.UpsertPR(newer); err != nil {
		t.Fatal(err)
	}
	got, _ := m.GetPR(5)
	if got.Author != "alice" || got.HeadSHA != "bb" {
		t.Fatalf("after author-less newer write: %+v, want author kept and sha bb", got)
	}
	rows, err := m.ListOpenPRsByBranchPrefix("issue-5-")
	if err != nil || len(rows) != 1 || rows[0].Author != "alice" {
		t.Fatalf("ListOpenPRsByBranchPrefix = %+v, %v", rows, err)
	}
}
