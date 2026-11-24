package tracker

import (
	"context"
	"testing"

	forges "github.com/git-pkgs/forge"
)

// TestWorkflowRunIsRunning (issue #1574): only executing runs count as
// running; queued and waiting runs are what the short CI-pending deadline
// exists to catch.
func TestWorkflowRunIsRunning(t *testing.T) {
	for status, want := range map[string]bool{
		"in_progress": true,  // GitHub
		"running":     true,  // GitLab, Gitea, Forgejo
		"RUNNING":     true,  // case-insensitive
		"queued":      false, // GitHub, not started
		"waiting":     false,
		"pending":     false,
		"requested":   false,
		"completed":   false,
		"":            false,
	} {
		if got := workflowRunIsRunning(status); got != want {
			t.Errorf("workflowRunIsRunning(%q) = %v, want %v", status, got, want)
		}
	}
}

// TestLatestRunsForSHA (issue #1574): a newer re-run hides older attempts of
// the same workflow, and runs of other commits are ignored. Runs are
// newest-first, as the forge lists them.
func TestLatestRunsForSHA(t *testing.T) {
	runs := []forges.CIRun{
		{Title: "CI", SHA: "abc", Status: "queued"},          // newest re-run
		{Title: "Lint", SHA: "other", Status: "in_progress"}, // other commit
		{Title: "CI", SHA: "abc", Status: "in_progress"},     // older attempt
		{Title: "Docs", SHA: "abc", Status: "completed"},
	}
	got := latestRunsForSHA(runs, "abc")
	if len(got) != 2 || got[0].Title != "CI" || got[0].Status != "queued" || got[1].Title != "Docs" {
		t.Fatalf("latestRunsForSHA = %+v", got)
	}
	running := false
	for _, r := range got {
		running = running || workflowRunIsRunning(r.Status)
	}
	if running {
		t.Fatal("a queued re-run must hide the older in_progress attempt")
	}
}

// TestCachedIsCIRunningWithoutCapability (issue #1574): an underlying tracker
// that cannot tell reports "not running" instead of failing.
func TestCachedIsCIRunningWithoutCapability(t *testing.T) {
	c, _, _ := cachedTestClient(t)
	running, err := c.IsCIRunning(context.Background(), "b", "sha")
	if err != nil || running {
		t.Fatalf("IsCIRunning = %v, %v; want false, nil", running, err)
	}
}
