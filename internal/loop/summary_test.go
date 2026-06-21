package loop

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	forges "github.com/git-pkgs/forge"
	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/lock"
)

func TestFormatNumber(t *testing.T) {
	tests := []struct {
		in   int
		want string
	}{
		{0, "0"},
		{9, "9"},
		{999, "999"},
		{1000, "1 000"},
		{1234567, "1 234 567"},
		{1000000000, "1 000 000 000"},
	}

	for _, tt := range tests {
		if got := formatNumber(tt.in); got != tt.want {
			t.Errorf("formatNumber(%d) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestUpdateIssueSummary(t *testing.T) {
	tmpDir := t.TempDir()

	// Initialize fake tracker and runner
	f := &fakeTracker{
		issues:    map[int]*forges.Issue{},
		comments:  map[int][]string{},
		ensured:   map[string]bool{},
		labelDesc: map[string]string{},
	}
	f.add(1, "guettli", "open", "loop/plan")
	f.issues[1].Body = "Original issue body text."

	runner := &Runner{
		Loop:      &config.Loop{Name: "r"},
		IssuesDir: tmpDir,
		Tracker:   f,
		Now: func() time.Time {
			return time.Date(2026, 6, 7, 10, 0, 0, 0, time.UTC)
		},
		Dispatcher: localTestDispatcher{},
	}

	// 1. Run 1: Completed successfully
	run1Dir := filepath.Join(runner.metaDir(1), "run-20260607T094000.000000000Z")
	if err := os.MkdirAll(run1Dir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeRunStats(run1Dir, agent.Result{
		InputTokens:  1234,
		OutputTokens: 567,
	}, true, time.Date(2026, 6, 7, 9, 41, 0, 0, time.UTC))

	// 2. Run 2: Failed/crashed
	run2Dir := filepath.Join(runner.metaDir(1), "run-20260607T094500.000000000Z")
	if err := os.MkdirAll(run2Dir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeRunStats(run2Dir, agent.Result{
		InputTokens:  500,
		OutputTokens: 100,
	}, false, time.Date(2026, 6, 7, 9, 47, 0, 0, time.UTC))

	// 3. Run 3: Running (lock held and live)
	run3Dir := filepath.Join(runner.metaDir(1), "run-20260607T095000.000000000Z")
	if err := os.MkdirAll(run3Dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Write a live lock for Run 3. Wait, we need to create a dummy lock that lock.IsHeldLive can detect.
	// Since lock.IsHeldLive checks if the PID is running, let's write a lock with our own PID.
	ourPID := os.Getpid()
	lockInfo := lock.Info{
		PID:   ourPID,
		Match: filepath.Base(os.Args[0]),
	}
	lockPath := runner.lockPath(1)
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		t.Fatal(err)
	}
	lockData, err := json.Marshal(lockInfo)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lockPath, lockData, 0o644); err != nil {
		t.Fatal(err)
	}

	// Now run the update summary
	ctx := context.Background()
	issue, err := f.GetIssue(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}

	if err := runner.updateIssueSummary(ctx, issue); err != nil {
		t.Fatalf("updateIssueSummary: %v", err)
	}

	// Verify the updated issue body contains the summary table
	updatedIssue, err := f.GetIssue(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(updatedIssue.Body, "<!-- agentloop-summary -->") {
		t.Errorf("Updated body does not contain summary marker. Got:\n%s", updatedIssue.Body)
	}
	if !strings.Contains(updatedIssue.Body, "Original issue body text.") {
		t.Errorf("Original issue body text was not preserved. Got:\n%s", updatedIssue.Body)
	}

	// Check for success run in table
	if !strings.Contains(updatedIssue.Body, "| 1 | 2026-06-07 09:40:00 | 2026-06-07 09:41:00 | success | 1 234 | 567 |") {
		t.Errorf("Summary table does not contain expected success run row. Got:\n%s", updatedIssue.Body)
	}

	// Check for failed run in table
	if !strings.Contains(updatedIssue.Body, "| 2 | 2026-06-07 09:45:00 | 2026-06-07 09:47:00 | failed | 500 | 100 |") {
		t.Errorf("Summary table does not contain expected failed run row. Got:\n%s", updatedIssue.Body)
	}

	// Check for running run in table (ended should be "—" and status "running")
	if !strings.Contains(updatedIssue.Body, "| 3 | 2026-06-07 09:50:00 | — | running | — | — |") {
		t.Errorf("Summary table does not contain expected running run row. Got:\n%s", updatedIssue.Body)
	}
}
