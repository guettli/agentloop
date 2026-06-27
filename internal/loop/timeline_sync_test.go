package loop

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/tracker"
)

// TestSyncTimelineSectionUpsertsBlock covers the happy path: an issue with a
// short label history gets the agentloop:timeline block appended to its body.
func TestSyncTimelineSectionUpsertsBlock(t *testing.T) {
	f := newFake()
	f.add(7, "guettli", "open", "loop/code")
	f.issues[7].Body = "Feature foo.\n"

	r := newRunner(t, f, stub(t, "true"))
	r.Now = func() time.Time {
		return time.Date(2026, 6, 26, 12, 30, 0, 0, time.UTC)
	}
	f.labelEvents[7] = []tracker.LabelEvent{
		{Name: "loop/plan", Action: tracker.LabelActionLabeled, CreatedAt: time.Date(2026, 6, 26, 12, 0, 0, 0, time.UTC)},
		{Name: "loop/plan", Action: tracker.LabelActionUnlabeled, CreatedAt: time.Date(2026, 6, 26, 12, 5, 0, 0, time.UTC)},
		{Name: "loop/plan-done", Action: tracker.LabelActionLabeled, CreatedAt: time.Date(2026, 6, 26, 12, 5, 0, 0, time.UTC)},
		{Name: "loop/plan-done", Action: tracker.LabelActionUnlabeled, CreatedAt: time.Date(2026, 6, 26, 12, 20, 0, 0, time.UTC)},
		{Name: "loop/code", Action: tracker.LabelActionLabeled, CreatedAt: time.Date(2026, 6, 26, 12, 20, 0, 0, time.UTC)},
	}

	if err := r.syncTimelineSection(context.Background(), f.issues[7]); err != nil {
		t.Fatalf("syncTimelineSection: %v", err)
	}

	body := f.issues[7].Body
	if !strings.Contains(body, "<!-- agentloop:timeline -->") {
		t.Fatalf("timeline marker missing from body:\n%s", body)
	}
	if !strings.Contains(body, "<details>") || !strings.Contains(body, "<summary>") {
		t.Errorf("timeline block should be a collapsed <details>, got:\n%s", body)
	}
	if !strings.Contains(body, "💤 waiting for human") {
		t.Errorf("expected the plan-done → code WaitForDecision row, got:\n%s", body)
	}
}

// TestSyncTimelineSectionNoOpWhenEmpty: an issue with no events and no
// existing block triggers neither a GetIssue nor an UpdateIssueBody so the
// hot path stays cheap.
func TestSyncTimelineSectionNoOpWhenEmpty(t *testing.T) {
	f := newFake()
	f.add(11, "guettli", "open")
	f.issues[11].Body = "nothing to see"

	r := newRunner(t, f, stub(t, "true"))
	before := f.bodyUpdates[11]
	if err := r.syncTimelineSection(context.Background(), f.issues[11]); err != nil {
		t.Fatalf("syncTimelineSection: %v", err)
	}
	if got := f.bodyUpdates[11]; got != before {
		t.Errorf("UpdateIssueBody should not have been called, before=%d after=%d", before, got)
	}
}

// TestSyncTimelineSectionRemovesStaleBlock: an issue that previously had a
// timeline block but now reports no events (e.g. the loop was reset) has the
// block stripped on the next sync.
func TestSyncTimelineSectionRemovesStaleBlock(t *testing.T) {
	f := newFake()
	f.add(13, "guettli", "open")
	f.issues[13].Body = "feature\n\n<!-- agentloop:timeline -->\nstale\n<!-- /agentloop:timeline -->\n"

	r := newRunner(t, f, stub(t, "true"))
	r.Now = func() time.Time { return time.Date(2026, 6, 26, 12, 30, 0, 0, time.UTC) }

	if err := r.syncTimelineSection(context.Background(), f.issues[13]); err != nil {
		t.Fatalf("syncTimelineSection: %v", err)
	}
	body := f.issues[13].Body
	if strings.Contains(body, "<!-- agentloop:timeline -->") {
		t.Errorf("stale timeline block should have been stripped, got:\n%s", body)
	}
}

// TestRefreshAndSummarizePreservesTimeline: the timeline block must
// survive the summary refresh, i.e. it must live above the summary
// delimiter so updateIssueSummary's "userBody = body[:idx]" keeps it
// across ticks. Regression cover for the ordering decision in
// refreshAndSummarize (issue #502).
func TestRefreshAndSummarizePreservesTimeline(t *testing.T) {
	f := newFake()
	f.add(9, "guettli", "open", "loop/code")
	f.issues[9].Body = "Feature foo.\n"

	r := newRunner(t, f, stub(t, "true"))
	r.Now = func() time.Time {
		return time.Date(2026, 6, 26, 12, 30, 0, 0, time.UTC)
	}
	f.labelEvents[9] = []tracker.LabelEvent{
		{Name: "loop/code", Action: tracker.LabelActionLabeled, CreatedAt: time.Date(2026, 6, 26, 12, 0, 0, 0, time.UTC)},
	}

	r.refreshAndSummarize(context.Background(), 9)
	r.refreshAndSummarize(context.Background(), 9)

	body := f.issues[9].Body
	if !strings.Contains(body, "<!-- agentloop:timeline -->") {
		t.Fatalf("timeline block was lost after summary refresh:\n%s", body)
	}
}

// TestSyncTimelineSectionForgeWithoutLabelTimings: a forge whose
// ListIssueLabelEvents returns ErrLabelTimingUnsupported still produces a
// timeline from runs alone (degrades gracefully instead of failing).
func TestSyncTimelineSectionForgeWithoutLabelTimings(t *testing.T) {
	f := newFake()
	f.add(15, "guettli", "open", "loop/code")
	f.issues[15].Body = "Feature."
	f.labelEventsErr[15] = tracker.ErrLabelTimingUnsupported

	r := newRunner(t, f, stub(t, "true"))
	r.Now = func() time.Time { return time.Date(2026, 6, 26, 12, 30, 0, 0, time.UTC) }

	if err := r.syncTimelineSection(context.Background(), f.issues[15]); err != nil {
		t.Fatalf("syncTimelineSection: %v", err)
	}
	body := f.issues[15].Body
	// No runs and no label events → no block written.
	if strings.Contains(body, "<!-- agentloop:timeline -->") {
		t.Errorf("no events should not have produced a timeline block, got:\n%s", body)
	}
}
