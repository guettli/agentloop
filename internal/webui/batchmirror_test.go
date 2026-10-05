package webui

import (
	"sync/atomic"
	"testing"
	"time"
)

// TestListPathBatchesMirrorReads is the regression test for the N+1 this
// change removes: the loop view used to ask the mirror for one issue at a
// time, so a sweep of production's 1,671 issues was 1,671 point queries --
// twice per five-second tick, since the dashboard and issues/runs ticks each
// sweep independently.
//
// Asserts the shape, not a duration: with the batch callback wired, the
// per-issue callback must not be called at all, and the rows must still land.
func TestListPathBatchesMirrorReads(t *testing.T) {
	s, _ := newTestServer(t)
	now := time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)
	for _, n := range []int{1, 2, 3, 4, 5} {
		writeAPITestIssue(t, s.cfg.Data.DataDir, "demo", n, "plan", now)
	}

	var pointCalls, batchCalls atomic.Int64
	s.cfg.Data.IssueMirror = func(_ string, n int, _ bool) IssueMirrorRow {
		pointCalls.Add(1)
		return IssueMirrorRow{Title: "point", State: "open", OK: true}
	}
	s.cfg.Data.IssueMirrorAll = func(loop string) map[int]IssueMirrorRow {
		batchCalls.Add(1)
		out := map[int]IssueMirrorRow{}
		for _, n := range []int{1, 2, 3, 4, 5} {
			out[n] = IssueMirrorRow{Title: "batch", State: "open", BodyPreview: "p", OK: true}
		}
		return out
	}

	issues, _, err := s.cfg.Data.IssuesWindow("demo", 0, 50, now, IssueFilter{})
	if err != nil {
		t.Fatalf("IssuesWindow: %v", err)
	}
	if len(issues) != 5 {
		t.Fatalf("got %d issues, want 5", len(issues))
	}
	if got := batchCalls.Load(); got != 1 {
		t.Errorf("batch callback called %d times, want exactly 1 for the whole loop", got)
	}
	if got := pointCalls.Load(); got != 0 {
		t.Errorf("per-issue callback called %d times; the batch should have served every row", got)
	}
	for _, iv := range issues {
		if iv.Title != "batch" {
			t.Errorf("issue %d took its row from the point lookup (%q), not the batch", iv.Number, iv.Title)
		}
		if iv.BodyPreview != "p" {
			t.Errorf("issue %d lost its preview through the batch path", iv.Number)
		}
	}
}

// TestListPathFallsBackWithoutBatch pins the nil-tolerance: `agentloop serve`
// and anything else that wires only the point callback must keep working.
func TestListPathFallsBackWithoutBatch(t *testing.T) {
	s, _ := newTestServer(t)
	now := time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)
	writeAPITestIssue(t, s.cfg.Data.DataDir, "demo", 1, "plan", now)

	var pointCalls atomic.Int64
	s.cfg.Data.IssueMirror = func(_ string, _ int, _ bool) IssueMirrorRow {
		pointCalls.Add(1)
		return IssueMirrorRow{Title: "point", State: "open", OK: true}
	}
	s.cfg.Data.IssueMirrorAll = nil

	issues, _, err := s.cfg.Data.IssuesWindow("demo", 0, 50, now, IssueFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(issues) != 1 || issues[0].Title != "point" {
		t.Errorf("fallback path did not serve the row: %+v", issues)
	}
	if pointCalls.Load() == 0 {
		t.Error("point callback was never used despite no batch being wired")
	}
}

// TestBatchMissIsNotRefetched: an issue on disk that the mirror does not know
// about must not fall back to a point query -- the batch already told us it is
// absent, and re-asking once per unknown issue would reinstate the N+1 for
// exactly the loops that are mid-sync.
func TestBatchMissIsNotRefetched(t *testing.T) {
	s, _ := newTestServer(t)
	now := time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)
	writeAPITestIssue(t, s.cfg.Data.DataDir, "demo", 9, "plan", now)

	var pointCalls atomic.Int64
	s.cfg.Data.IssueMirror = func(_ string, _ int, _ bool) IssueMirrorRow {
		pointCalls.Add(1)
		return IssueMirrorRow{Title: "point", State: "open", OK: true}
	}
	s.cfg.Data.IssueMirrorAll = func(string) map[int]IssueMirrorRow {
		return map[int]IssueMirrorRow{} // mirror knows nothing yet
	}

	if _, _, err := s.cfg.Data.IssuesWindow("demo", 0, 50, now, IssueFilter{}); err != nil {
		t.Fatal(err)
	}
	if got := pointCalls.Load(); got != 0 {
		t.Errorf("a batch miss triggered %d point queries; that reinstates the N+1", got)
	}
}
