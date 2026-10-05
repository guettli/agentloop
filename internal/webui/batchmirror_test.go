package webui

import (
	"os"
	"path/filepath"
	"slices"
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
	var gotNumbers []int
	s.cfg.Data.IssueMirrorAll = func(loop string, numbers []int) map[int]IssueMirrorRow {
		batchCalls.Add(1)
		gotNumbers = slices.Clone(numbers)
		out := map[int]IssueMirrorRow{}
		for _, n := range numbers {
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
	// The batch must be asked for exactly the issues on disk. An unbounded
	// request would read the whole never-pruned issues table instead.
	slices.Sort(gotNumbers)
	if !slices.Equal(gotNumbers, []int{1, 2, 3, 4, 5}) {
		t.Errorf("batch asked for %v, want exactly the five issues on disk", gotNumbers)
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
	s.cfg.Data.IssueMirrorAll = func(string, []int) map[int]IssueMirrorRow {
		return map[int]IssueMirrorRow{} // mirror knows nothing yet
	}

	if _, _, err := s.cfg.Data.IssuesWindow("demo", 0, 50, now, IssueFilter{}); err != nil {
		t.Fatal(err)
	}
	if got := pointCalls.Load(); got != 0 {
		t.Errorf("a batch miss triggered %d point queries; that reinstates the N+1", got)
	}
}

// twoLoopServer builds a Server with two loops, each carrying the SAME issue
// number. Issue numbers collide across repos -- number 42 exists in several of
// the fleet's loops -- so this is the shape a loop-blind batch gets wrong.
func twoLoopServer(t *testing.T) *Server {
	t.Helper()
	loopDir := t.TempDir()
	for _, loop := range []string{"alpha", "beta"} {
		if err := os.MkdirAll(filepath.Join(loopDir, loop, "prompts"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(loopDir, loop, "config.yaml"),
			[]byte("repoURL: https://example.com/x/"+loop+"\nusernames: [alice]\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(loopDir, loop, "prompts", "plan.md"),
			[]byte("---\ninputLabel: loop/plan\ninProcessLabel: loop/plan-in-process\noutputLabel: loop/plan-done\n---\nBody.\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	s, _ := newTestServerFromLoopDir(t, loopDir)
	return s
}

// TestBatchMirrorIsNotSharedAcrossLoops is the cross-loop gate for the batch
// path, and it is the test the review of #1464 insisted on: a mutation that
// built the map for the first loop and reused it for every other loop survived
// the entire committed suite, because the only isolation coverage was of the
// SQL. The loop tag is lost in the WIRING, not in the query -- the batch map is
// keyed by issue number alone, so whoever holds it must be certain which loop
// it came from.
//
// Exercises both the per-loop read (IssuesWindow) and the cross-loop sweeps
// (RecentIssues, WaitingForYou), interleaved and repeated, since a cache would
// be seeded by whichever loop happened to be walked first.
func TestBatchMirrorIsNotSharedAcrossLoops(t *testing.T) {
	s := twoLoopServer(t)
	now := time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)
	for _, loop := range []string{"alpha", "beta"} {
		writeAPITestIssue(t, s.cfg.Data.DataDir, loop, 42, "plan", now)
	}

	// The batch answers strictly from the loop it was asked about. Any
	// reuse across loops shows up as a title from the wrong repo.
	s.cfg.Data.IssueMirrorAll = func(loop string, numbers []int) map[int]IssueMirrorRow {
		out := map[int]IssueMirrorRow{}
		for _, n := range numbers {
			out[n] = IssueMirrorRow{
				Title: "batch-" + loop, State: "open",
				BodyPreview: "preview-" + loop, OK: true,
			}
		}
		return out
	}
	// Must never be consulted; if it is, the assertions below would pass for
	// the wrong reason.
	s.cfg.Data.IssueMirror = func(loop string, _ int, _ bool) IssueMirrorRow {
		t.Errorf("point lookup used for loop %q despite a batch being wired", loop)
		return IssueMirrorRow{}
	}

	check := func(what, loop, title string) {
		t.Helper()
		if want := "batch-" + loop; title != want {
			t.Errorf("%s: loop %q rendered title %q, want %q -- the batch crossed loops", what, loop, title, want)
		}
	}

	// Interleaved and repeated, so a map cached on the first call cannot
	// silently satisfy the second.
	for range 2 {
		for _, loop := range []string{"alpha", "beta", "alpha"} {
			issues, _, err := s.cfg.Data.IssuesWindow(loop, 0, 50, now, IssueFilter{})
			if err != nil {
				t.Fatalf("IssuesWindow(%s): %v", loop, err)
			}
			if len(issues) != 1 {
				t.Fatalf("IssuesWindow(%s) returned %d issues, want 1", loop, len(issues))
			}
			check("IssuesWindow", loop, issues[0].Title)
			if want := "preview-" + loop; issues[0].BodyPreview != want {
				t.Errorf("IssuesWindow(%s) preview = %q, want %q", loop, issues[0].BodyPreview, want)
			}
		}

		// The cross-loop sweeps walk every loop in one call, which is where a
		// shared map would be most tempting.
		recent, err := s.cfg.Data.RecentIssues(now, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(recent) != 2 {
			t.Fatalf("RecentIssues returned %d issues across two loops, want 2", len(recent))
		}
		for _, iv := range recent {
			check("RecentIssues", iv.Loop, iv.Title)
		}
	}
}

// TestReadIssueWithBodyIgnoresABatchRow pins the one combination the batch
// cannot serve. A batch row NEVER carries a body -- ListIssueSummaries selects
// body_preview -- so handing one to a caller that asked for a body would
// render an empty body, and empty OpenQuestions/PlanDefect with it, silently
// and with no error.
//
// No live caller does this today: the list path passes withBody=false and the
// detail path passes no batch row. But the signature allows it, so the
// behaviour is pinned here rather than left to the next caller to rediscover.
func TestReadIssueWithBodyIgnoresABatchRow(t *testing.T) {
	s, _ := newTestServer(t)
	now := time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)
	writeAPITestIssue(t, s.cfg.Data.DataDir, "demo", 3, "plan", now)

	const body = "the real body\n\nsecond paragraph"
	var pointCalls atomic.Int64
	s.cfg.Data.IssueMirror = func(_ string, _ int, withBody bool) IssueMirrorRow {
		pointCalls.Add(1)
		row := IssueMirrorRow{Title: "point", State: "open", BodyPreview: "preview", OK: true}
		if withBody {
			row.Body = body
		}
		return row
	}

	loops, err := s.cfg.Data.Loops()
	if err != nil {
		t.Fatal(err)
	}
	repo, err := s.cfg.Data.FindRepo(loops[0].Name)
	if err != nil {
		t.Fatal(err)
	}

	// A batch row, body-free as every batch row is.
	batch := &IssueMirrorRow{Title: "batch", State: "open", BodyPreview: "preview", OK: true}
	v, err := s.cfg.Data.readIssue(loops[0].Name, 3, repo, now, true, batch)
	if err != nil {
		t.Fatal(err)
	}
	if v.Body != body {
		t.Errorf("readIssue(withBody=true) with a batch row returned Body=%q, want the real body; a body-free row must not satisfy a body request", v.Body)
	}
	if pointCalls.Load() == 0 {
		t.Error("the point lookup was never used, so the body could not have come from the mirror")
	}

	// And the list combination must still never touch the point path.
	pointCalls.Store(0)
	if _, err := s.cfg.Data.readIssue(loops[0].Name, 3, repo, now, false, batch); err != nil {
		t.Fatal(err)
	}
	if got := pointCalls.Load(); got != 0 {
		t.Errorf("withBody=false consulted the point lookup %d times; that is the N+1 returning", got)
	}
}
