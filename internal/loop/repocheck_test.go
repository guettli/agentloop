package loop

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	forges "github.com/git-pkgs/forge"

	"github.com/guettli/agentloop/internal/config"
)

// repoCheckRunner builds a minimal Runner wired to the in-memory fakeTracker.
// fileRepoCheckReport touches r.Tracker, r.Repo.Name and the per-issue meta
// store (r.IssuesDir), so a temp IssuesDir is wired for the durable state.
func repoCheckRunner(t *testing.T, f *fakeTracker) *Runner {
	t.Helper()
	return &Runner{
		Repo:      &config.Repo{Name: "r", Config: &config.Config{}},
		Tracker:   f,
		IssuesDir: filepath.Join(t.TempDir(), "issues"),
	}
}

// reportIssues returns the numbers of the report-marker-labelled issues the
// fake holds, so a test can assert how many reports were filed.
func reportIssues(f *fakeTracker) []int {
	var out []int
	for n, is := range f.issues {
		if hasLabel(*is, RepoCheckReportLabel) {
			out = append(out, n)
		}
	}
	return out
}

// reportList returns the report-marker-labelled issues so latestReportNumber
// can be exercised the way fileRepoCheckReport uses it.
func reportList(f *fakeTracker) []forges.Issue {
	var out []forges.Issue
	for _, is := range f.issues {
		if hasLabel(*is, RepoCheckReportLabel) {
			out = append(out, *is)
		}
	}
	return out
}

func itoa(n int) string { return strconv.Itoa(n) }

// latestReportNumber returns the highest issue number among the given report
// issues, or 0 when there is none — the report ordering the chain asserts on.
func latestReportNumber(issues []forges.Issue) int {
	highest := 0
	for _, iss := range issues {
		if iss.Number > highest {
			highest = iss.Number
		}
	}
	return highest
}

func TestFileRepoCheckReport_First(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/repo-check-in-process") // the trigger issue
	r := repoCheckRunner(t, f)

	const runID = "run-20260822T193015.123456789Z"
	if err := r.fileReport(context.Background(), repoCheckReportSpec, 1, "## Verdict\nready\n", "", runID); err != nil {
		t.Fatalf("fileRepoCheckReport: %v", err)
	}

	reports := reportIssues(f)
	if len(reports) != 1 {
		t.Fatalf("want exactly one report issue, got %v", reports)
	}
	rep := f.issues[reports[0]]

	// Labelled with the marker (for chaining) plus loop/plan (so the planner
	// picks up the gaps).
	if !hasLabel(*rep, RepoCheckReportLabel) || !hasLabel(*rep, "loop/plan") {
		t.Fatalf("report labels = %v, want %s + loop/plan", labelNames(*rep), RepoCheckReportLabel)
	}
	// Body carries the idempotency marker and the report, and — since this is
	// the first report — no back-link.
	if !strings.Contains(rep.Body, reportRunMarker(repoCheckReportSpec, runID)) {
		t.Errorf("report body missing run marker:\n%s", rep.Body)
	}
	if !strings.Contains(rep.Body, "## Verdict") {
		t.Errorf("report body missing the agent report:\n%s", rep.Body)
	}
	if strings.Contains(rep.Body, "Previous readiness check") {
		t.Errorf("first report should have no back-link:\n%s", rep.Body)
	}
	// Title is derived from the run timestamp, not a wall clock.
	if want := "Repo readiness check — 2026-08-22 19:30:15 UTC"; rep.Title != want {
		t.Errorf("title = %q, want %q", rep.Title, want)
	}
	// Marker label was ensured before the create.
	if !f.ensured[RepoCheckReportLabel] {
		t.Errorf("marker label %q was not ensured", RepoCheckReportLabel)
	}
	// The trigger got a pointer comment; no forward-link exists (no predecessor).
	if got := f.comments[1]; len(got) != 1 || !strings.Contains(got[0], "#"+itoa(rep.Number)) {
		t.Errorf("trigger pointer comment = %v, want one referencing #%d", got, rep.Number)
	}
}

func TestFileRepoCheckReport_ChainsToPrevious(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/repo-check-in-process")
	r := repoCheckRunner(t, f)

	if err := r.fileReport(context.Background(), repoCheckReportSpec, 1, "first report", "", "run-20260822T193015.000000000Z"); err != nil {
		t.Fatalf("first: %v", err)
	}
	first := latestReportNumber(reportList(f))

	if err := r.fileReport(context.Background(), repoCheckReportSpec, 1, "second report", "", "run-20260822T194500.000000000Z"); err != nil {
		t.Fatalf("second: %v", err)
	}

	reports := reportIssues(f)
	if len(reports) != 2 {
		t.Fatalf("want two report issues, got %v", reports)
	}
	second := latestReportNumber(reportList(f))
	if second <= first {
		t.Fatalf("second report #%d should be newer than first #%d", second, first)
	}

	// The new report links back to its predecessor...
	if body := f.issues[second].Body; !strings.Contains(body, "Previous readiness check: #"+itoa(first)) {
		t.Errorf("second report missing back-link to #%d:\n%s", first, body)
	}
	// ...and the predecessor got a forward-link comment to the new report.
	fwd := f.comments[first]
	if len(fwd) != 1 || !strings.Contains(fwd[0], "#"+itoa(second)) {
		t.Errorf("predecessor forward-link = %v, want one referencing #%d", fwd, second)
	}
}

func TestFileRepoCheckReport_Idempotent(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/repo-check-in-process")
	r := repoCheckRunner(t, f)

	const runID = "run-20260822T193015.123456789Z"
	for i := range 3 {
		if err := r.fileReport(context.Background(), repoCheckReportSpec, 1, "same run", "", runID); err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
	}
	if reports := reportIssues(f); len(reports) != 1 {
		t.Fatalf("re-filing the same run must not duplicate: got %v", reports)
	}
	// And it must not spam the trigger with a pointer comment on every retry.
	if got := len(f.comments[1]); got != 1 {
		t.Errorf("trigger pointer comments = %d, want 1", got)
	}
}

// TestFileRepoCheckReport_DurableAcrossBodyRewrite guards finding #1: the
// report carries loop/plan and the planner rewrites its body (updateIssueBody),
// dropping the in-body run marker. A retry of the same run must still recognise
// the report as already filed — via the durable meta record, not the mutated
// body — and not duplicate it.
func TestFileRepoCheckReport_DurableAcrossBodyRewrite(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/repo-check-in-process")
	r := repoCheckRunner(t, f)

	const runID = "run-20260822T193015.123456789Z"
	if err := r.fileReport(context.Background(), repoCheckReportSpec, 1, "report", "", runID); err != nil {
		t.Fatalf("first: %v", err)
	}
	reports := reportIssues(f)
	if len(reports) != 1 {
		t.Fatalf("want one report, got %v", reports)
	}
	// The planner rewrites the report body and the run marker is gone.
	f.issues[reports[0]].Body = "# Plan\n\nrewritten by the planner; marker dropped"

	if err := r.fileReport(context.Background(), repoCheckReportSpec, 1, "report", "", runID); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if got := reportIssues(f); len(got) != 1 {
		t.Fatalf("a body rewrite must not cause a duplicate report: got %v", got)
	}
	if got := len(f.comments[1]); got != 1 {
		t.Errorf("retry must not re-post the trigger pointer: comments = %d, want 1", got)
	}
}

// TestFileRepoCheckReport_AdoptsOnMetaWipe guards the secondary body-marker
// guard: if the meta dir is wiped (fresh volume) after the report was filed but
// before the run finished, the retry re-adopts the existing report via its body
// marker instead of filing a duplicate.
func TestFileRepoCheckReport_AdoptsOnMetaWipe(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/repo-check-in-process")
	r := repoCheckRunner(t, f)

	const runID = "run-20260822T193015.123456789Z"
	if err := r.fileReport(context.Background(), repoCheckReportSpec, 1, "report", "", runID); err != nil {
		t.Fatalf("first: %v", err)
	}
	if err := os.RemoveAll(r.metaDir(1)); err != nil {
		t.Fatal(err)
	}
	if err := r.fileReport(context.Background(), repoCheckReportSpec, 1, "report", "", runID); err != nil {
		t.Fatalf("retry after meta wipe: %v", err)
	}
	if got := reportIssues(f); len(got) != 1 {
		t.Fatalf("meta wipe must re-adopt via the body marker, not duplicate: got %v", got)
	}
}

func TestRepoCheckTitle_FallbackOnBadID(t *testing.T) {
	if got := reportTitle(repoCheckReportSpec, "run-not-a-timestamp"); got != "Repo readiness check — not-a-timestamp" {
		t.Errorf("fallback title = %q", got)
	}
}
