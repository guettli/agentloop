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
)

// TestWriteRunStatsRoundTrip verifies the per-run sidecar persists the four
// fields downstream consumers rely on: EndTime (UTC), Success and the token
// counters. The Web UI's token overview and the collapsed timeline both decode
// this file directly, so the JSON layout is a stable contract.
func TestWriteRunStatsRoundTrip(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 6, 7, 9, 41, 0, 0, time.UTC)

	writeRunStats(dir, agent.Result{InputTokens: 1234, OutputTokens: 567}, true, now)

	data, err := os.ReadFile(filepath.Join(dir, "run-stats.json"))
	if err != nil {
		t.Fatalf("read run-stats.json: %v", err)
	}
	var got runStats
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !got.EndTime.Equal(now) {
		t.Errorf("EndTime = %s, want %s", got.EndTime, now)
	}
	if got.InputTokens != 1234 {
		t.Errorf("InputTokens = %d, want 1234", got.InputTokens)
	}
	if got.OutputTokens != 567 {
		t.Errorf("OutputTokens = %d, want 567", got.OutputTokens)
	}
	if !got.Success {
		t.Errorf("Success = false, want true")
	}
}

// TestSyncIssueUILinkStripsLegacySummaryBlock guards the migration path off
// the retired "Agentloop runs" markdown table: an issue body that still
// carries the trailing summaryDelimiter + "<!-- agentloop-summary -->" block
// from an older loop version has the entire trailing section stripped on the
// next refresh, leaving only the user's text and the new managed blocks.
func TestSyncIssueUILinkStripsLegacySummaryBlock(t *testing.T) {
	f := &fakeTracker{
		issues:    map[int]*forges.Issue{},
		comments:  map[int][]string{},
		ensured:   map[string]bool{},
		labelDesc: map[string]string{},
	}
	f.add(1, "guettli", "open", "loop/plan")
	f.issues[1].Body = "Original issue body text." + summaryDelimiter +
		"<!-- agentloop-summary -->\n**Agentloop runs**\n| # | Started | ... |\n"

	runner := &Runner{
		Loop:       &config.Loop{Name: "r"},
		IssuesDir:  t.TempDir(),
		Tracker:    f,
		Now:        func() time.Time { return time.Date(2026, 6, 7, 10, 0, 0, 0, time.UTC) },
		Dispatcher: localTestDispatcher{},
	}

	ctx := context.Background()
	issue, err := f.GetIssue(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := runner.syncIssueUILink(ctx, issue); err != nil {
		t.Fatalf("syncIssueUILink: %v", err)
	}
	updated, err := f.GetIssue(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(updated.Body, "Agentloop runs") {
		t.Errorf("legacy 'Agentloop runs' table must be stripped, got:\n%s", updated.Body)
	}
	if strings.Contains(updated.Body, "<!-- agentloop-summary -->") {
		t.Errorf("legacy summary marker must be stripped, got:\n%s", updated.Body)
	}
	if strings.Contains(updated.Body, summaryDelimiter) {
		t.Errorf("legacy summary delimiter must be stripped, got:\n%s", updated.Body)
	}
	if !strings.Contains(updated.Body, "Original issue body text.") {
		t.Errorf("user-authored body must be preserved, got:\n%s", updated.Body)
	}
}
