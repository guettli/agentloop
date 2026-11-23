package tracker

import "testing"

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
