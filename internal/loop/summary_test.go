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

func TestRenderRunDetail(t *testing.T) {
	tests := []struct {
		name string
		run  runSummary
		want string
	}{
		{
			name: "empty category renders empty so caller can substitute dash",
			run:  runSummary{Status: "success"},
			want: "",
		},
		{
			name: "agent exit without reason",
			run:  runSummary{Status: "failed", Category: categoryAgentExit},
			want: "agent: exit",
		},
		{
			name: "agent hung carries reason but no retry budget",
			run:  runSummary{Status: "failed", Category: categoryAgentHung, Reason: "Timeout"},
			want: "agent: hung (Timeout)",
		},
		{
			name: "infra retry surfaces dispatcher reason and budget position",
			run: runSummary{
				Status:       "failed",
				Category:     categoryInfraPodStart,
				Reason:       "ImagePullBackOff",
				RetryAttempt: 2,
				MaxRetries:   4,
			},
			want: "infra: pod-start (ImagePullBackOff; retry 2/4)",
		},
		{
			name: "infra escalation labels the budget-exhausting row",
			run: runSummary{
				Status:       "failed",
				Category:     categoryInfraPodStart,
				Reason:       "DeadlineExceeded",
				RetryAttempt: 4,
				MaxRetries:   4,
				Escalated:    true,
			},
			want: "infra: pod-start (DeadlineExceeded; escalated 4/4)",
		},
		{
			name: "timeout retry distinguishes mid-flight kill from infra start failure",
			run: runSummary{
				Status:       "timed_out",
				Category:     categoryTimeoutDeadline,
				Reason:       "DeadlineExceeded",
				RetryAttempt: 1,
				MaxRetries:   3,
			},
			want: "timeout: deadline (DeadlineExceeded; retry 1/3)",
		},
		{
			name: "external close renders without retry annotation",
			run:  runSummary{Status: "failed", Category: categoryExternalClosed},
			want: "external: closed",
		},
		{
			name: "retry annotation suppressed when MaxRetries is zero",
			run: runSummary{
				Status:       "failed",
				Category:     categoryInfraPodStart,
				Reason:       "Evicted",
				RetryAttempt: 1,
			},
			want: "infra: pod-start (Evicted)",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := renderRunDetail(tt.run); got != tt.want {
				t.Errorf("renderRunDetail() = %q, want %q", got, tt.want)
			}
		})
	}
}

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

// TestUpdateIssueSummaryFailureDetails verifies the per-issue runs table
// surfaces a non-success row's category, dispatcher reason and retry budget
// position (issue #496) so an operator can tell a hung pod-start from a
// crashed agent — and read a burst of infra retries as one
// retried-then-escalated incident — without scrolling through comments.
func TestUpdateIssueSummaryFailureDetails(t *testing.T) {
	tmpDir := t.TempDir()

	f := &fakeTracker{
		issues:    map[int]*forges.Issue{},
		comments:  map[int][]string{},
		ensured:   map[string]bool{},
		labelDesc: map[string]string{},
	}
	f.add(1, "guettli", "open", "loop/code-done")
	f.issues[1].Body = "Original body."

	runner := &Runner{
		Loop:      &config.Loop{Name: "r"},
		IssuesDir: tmpDir,
		Tracker:   f,
		Now: func() time.Time {
			return time.Date(2026, 6, 25, 5, 30, 0, 0, time.UTC)
		},
		Dispatcher: localTestDispatcher{},
	}

	// Successful baseline run so the Detail column shows "—" for a row
	// that did not fail.
	successDir := filepath.Join(runner.metaDir(1), "run-20260625T052000.000000000Z")
	if err := os.MkdirAll(successDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeRunStats(successDir, agent.Result{InputTokens: 6, OutputTokens: 2851}, true,
		time.Date(2026, 6, 25, 5, 21, 0, 0, time.UTC))

	// Two infra-failure rows from the same episode: a mid-budget retry and
	// the budget-exhausting escalation — together they prove a burst of
	// "failed" rows reads as one retried-then-escalated incident.
	infraRetryDir := filepath.Join(runner.metaDir(1), "run-20260625T052300.000000000Z")
	if err := os.MkdirAll(infraRetryDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeRunStatsInfra(infraRetryDir,
		agent.StartFailure{Reason: "ImagePullBackOff", Message: "back-off pulling image"},
		3, 4, false,
		time.Date(2026, 6, 25, 5, 23, 24, 0, time.UTC))

	infraEscalateDir := filepath.Join(runner.metaDir(1), "run-20260625T052400.000000000Z")
	if err := os.MkdirAll(infraEscalateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeRunStatsInfra(infraEscalateDir,
		agent.StartFailure{Reason: "ImagePullBackOff", Message: "back-off pulling image"},
		4, 4, true,
		time.Date(2026, 6, 25, 5, 24, 59, 0, time.UTC))

	// Mid-flight Job timeout row carries timeout: deadline plus retry
	// position; distinguishes a cut-short long task from an infra start
	// failure.
	timeoutDir := filepath.Join(runner.metaDir(1), "run-20260625T052500.000000000Z")
	if err := os.MkdirAll(timeoutDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeRunStatsTimedOut(timeoutDir,
		agent.Result{InputTokens: 1200, OutputTokens: 800},
		agent.StartFailure{Reason: "DeadlineExceeded", Message: "Job exceeded activeDeadlineSeconds"},
		1, 3, false,
		time.Date(2026, 6, 25, 5, 26, 0, 0, time.UTC))

	// Watchdog-killed hung agent: distinct from a Job timeout — Reason
	// is "Timeout" with no retry budget.
	hungDir := filepath.Join(runner.metaDir(1), "run-20260625T052700.000000000Z")
	if err := os.MkdirAll(hungDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeRunStatsHung(hungDir, 30*time.Minute,
		time.Date(2026, 6, 25, 5, 28, 0, 0, time.UTC))

	// Externally closed mid-run: distinguishes a deliberate shutdown from
	// an agent crash so the operator does not chase it.
	closedDir := filepath.Join(runner.metaDir(1), "run-20260625T052800.000000000Z")
	if err := os.MkdirAll(closedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeRunStatsClosed(closedDir, time.Date(2026, 6, 25, 5, 29, 0, 0, time.UTC))

	ctx := context.Background()
	issue, err := f.GetIssue(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := runner.updateIssueSummary(ctx, issue); err != nil {
		t.Fatalf("updateIssueSummary: %v", err)
	}
	updated, err := f.GetIssue(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	body := updated.Body

	// New Detail column header.
	if !strings.Contains(body, "| # | Started (UTC) | Ended (UTC) | Status | Tokens in | Tokens out | Detail |") {
		t.Errorf("summary table header missing Detail column. Body:\n%s", body)
	}

	// Success row leaves Detail empty (em-dash placeholder).
	if !strings.Contains(body, "| success | 6 | 2 851 | — |") {
		t.Errorf("success row should render '—' in Detail column. Body:\n%s", body)
	}

	// Infra retry row carries category + reason + retry annotation.
	if !strings.Contains(body, "infra: pod-start (ImagePullBackOff; retry 3/4)") {
		t.Errorf("expected infra retry Detail annotation. Body:\n%s", body)
	}

	// Infra escalation row marks the budget-exhausting row distinctly.
	if !strings.Contains(body, "infra: pod-start (ImagePullBackOff; escalated 4/4)") {
		t.Errorf("expected infra escalation Detail annotation. Body:\n%s", body)
	}

	// Mid-flight Job timeout row.
	if !strings.Contains(body, "timeout: deadline (DeadlineExceeded; retry 1/3)") {
		t.Errorf("expected timeout retry Detail annotation. Body:\n%s", body)
	}

	// Hung agent row.
	if !strings.Contains(body, "agent: hung (Timeout)") {
		t.Errorf("expected agent hung Detail annotation. Body:\n%s", body)
	}

	// External-closed row.
	if !strings.Contains(body, "external: closed") {
		t.Errorf("expected external closed Detail annotation. Body:\n%s", body)
	}

	// 0-token "agent never ran" rows must be visually distinct from a
	// crashed agent: the infra rows show "infra: pod-start" while a
	// crashed agent row would carry "agent: exit". Make sure we did not
	// accidentally collapse them.
	if strings.Contains(body, "infra: pod-start") && strings.Count(body, "agent: exit") > 0 {
		t.Errorf("seed scenario did not write an agent:exit row but body contains one; check helpers. Body:\n%s", body)
	}
}

// TestUpdateIssueSummaryForgeRateLimitNote verifies the agentloop summary
// block surfaces a forge (GitHub) rate-limit cooldown when one is recorded
// for the issue (issue #486). A future reset timestamp produces an indicator
// line above the runs table; an expired timestamp is cleared lazily so the
// next refresh removes the line.
func TestUpdateIssueSummaryForgeRateLimitNote(t *testing.T) {
	tmpDir := t.TempDir()

	f := &fakeTracker{
		issues:    map[int]*forges.Issue{},
		comments:  map[int][]string{},
		ensured:   map[string]bool{},
		labelDesc: map[string]string{},
	}
	f.add(1, "guettli", "open", "loop/code-done")
	f.issues[1].Body = "Original body."

	now := time.Date(2026, 6, 7, 10, 0, 0, 0, time.UTC)
	runner := &Runner{
		Loop:       &config.Loop{Name: "r"},
		IssuesDir:  tmpDir,
		Tracker:    f,
		Now:        func() time.Time { return now },
		Dispatcher: localTestDispatcher{},
	}

	// One completed run so the summary block exists in both passes — otherwise
	// the expired-pass write would short-circuit and leave the stale indicator
	// from the future-pass body in place.
	runDir := filepath.Join(runner.metaDir(1), "run-20260607T093000.000000000Z")
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeRunStats(runDir, agent.Result{InputTokens: 10, OutputTokens: 20}, true,
		time.Date(2026, 6, 7, 9, 31, 0, 0, time.UTC))

	// Future reset: indicator must appear inside the managed summary block.
	reset := now.Add(15 * time.Minute)
	if err := runner.store(1).Set(forgeRateLimitUntilKey, reset.UTC().Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	issue, err := f.GetIssue(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := runner.updateIssueSummary(ctx, issue); err != nil {
		t.Fatalf("updateIssueSummary: %v", err)
	}
	updated, err := f.GetIssue(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(updated.Body, "Waiting on GitHub API rate limit") {
		t.Errorf("summary missing rate-limit indicator. Body:\n%s", updated.Body)
	}
	if !strings.Contains(updated.Body, reset.UTC().Format("2006-01-02 15:04:05 UTC")) {
		t.Errorf("summary missing reset timestamp %s. Body:\n%s",
			reset.UTC().Format("2006-01-02 15:04:05 UTC"), updated.Body)
	}
	if !strings.Contains(updated.Body, "<!-- agentloop-forge-ratelimit -->") {
		t.Errorf("summary missing forge-ratelimit marker. Body:\n%s", updated.Body)
	}
	if !strings.Contains(updated.Body, "<!-- agentloop-summary -->") {
		t.Errorf("forge-ratelimit indicator must live inside the agentloop-summary block. Body:\n%s", updated.Body)
	}

	// Expired reset: indicator must disappear and the key must be cleared.
	past := now.Add(-time.Minute)
	if err := runner.store(1).Set(forgeRateLimitUntilKey, past.UTC().Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	issue, err = f.GetIssue(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := runner.updateIssueSummary(ctx, issue); err != nil {
		t.Fatalf("updateIssueSummary (expired): %v", err)
	}
	updated, err = f.GetIssue(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(updated.Body, "Waiting on GitHub API rate limit") {
		t.Errorf("expired reset must not render indicator. Body:\n%s", updated.Body)
	}
	if v, ok, _ := runner.store(1).Get(forgeRateLimitUntilKey); ok && strings.TrimSpace(v) != "" {
		t.Errorf("expired forgeRateLimitUntilKey not cleared, got %q", v)
	}
}
