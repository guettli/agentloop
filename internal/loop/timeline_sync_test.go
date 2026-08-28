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
	// The same sync call writes the wait-state note at the top of the body
	// (#537). Both blocks are upserted together so a reader never sees the
	// timeline table without the matching one-line summary, and vice versa.
	if !strings.Contains(body, "<!-- agentloop:waitstate -->") {
		t.Errorf("wait-state marker missing from body:\n%s", body)
	}
	if !strings.Contains(body, "**Current state:**") {
		t.Errorf("expected the Current state note alongside the timeline table, got:\n%s", body)
	}
	i := strings.Index(body, "<!-- agentloop:waitstate -->")
	j := strings.Index(body, "<!-- agentloop:timeline -->")
	if i < 0 || j < 0 || i >= j {
		t.Errorf("expected wait-state block above timeline block, got positions wait=%d timeline=%d", i, j)
	}
}

// TestSyncTimelineSectionRendersRunStatusLedger covers the #1177 coalescing:
// a populated run-status ledger surfaces as a single agentloop:runstatus block
// in the body, re-syncing is byte-identical (no #665 churn), and clearing the
// ledger strips the block on the next sync so a healthy issue shows nothing.
func TestSyncTimelineSectionRendersRunStatusLedger(t *testing.T) {
	f := newFake()
	f.add(31, "guettli", "open", "loop/code-in-process")
	f.issues[31].Body = "Fix the bug.\n"

	r := newRunner(t, f, stub(t, "true"))
	r.Now = func() time.Time { return time.Date(2026, 6, 26, 12, 30, 0, 0, time.UTC) }

	// Simulate two consecutive infra failures on the same issue: they coalesce
	// onto one ledger entry rather than piling up as two comments.
	if err := r.postRunStatus(31, runStatusSigInfra, "worker Pod OOMKilled, retrying (attempt 1/5)."); err != nil {
		t.Fatalf("postRunStatus: %v", err)
	}
	if err := r.postRunStatus(31, runStatusSigInfra, "worker Pod OOMKilled, retrying (attempt 2/5)."); err != nil {
		t.Fatalf("postRunStatus: %v", err)
	}

	if err := r.syncTimelineSection(context.Background(), f.issues[31]); err != nil {
		t.Fatalf("syncTimelineSection: %v", err)
	}
	body := f.issues[31].Body
	if !strings.Contains(body, "<!-- agentloop:runstatus -->") {
		t.Fatalf("run-status marker missing from body:\n%s", body)
	}
	if strings.Count(body, "<!-- agentloop:runstatus -->") != 1 {
		t.Errorf("expected exactly one run-status block, got:\n%s", body)
	}
	if !strings.Contains(body, "attempt 2/5") {
		t.Errorf("run-status block should carry the latest note, got:\n%s", body)
	}
	if !strings.Contains(body, "occurred ×2") {
		t.Errorf("two same-kind failures should show an occurrence count, got:\n%s", body)
	}
	if !strings.Contains(body, "Fix the bug.") {
		t.Errorf("original body should survive, got:\n%s", body)
	}

	// Re-syncing with an unchanged ledger must not rewrite the body (#665).
	before := f.issues[31].Body
	if err := r.syncTimelineSection(context.Background(), f.issues[31]); err != nil {
		t.Fatalf("syncTimelineSection (second): %v", err)
	}
	if f.issues[31].Body != before {
		t.Errorf("steady-state re-sync churned the body:\nbefore:\n%s\nafter:\n%s", before, f.issues[31].Body)
	}

	// Clearing the ledger (a terminal transition) strips the block next sync.
	r.clearRunStatus(31)
	if err := r.syncTimelineSection(context.Background(), f.issues[31]); err != nil {
		t.Fatalf("syncTimelineSection (after clear): %v", err)
	}
	if strings.Contains(f.issues[31].Body, "agentloop:runstatus") {
		t.Errorf("cleared ledger should strip the run-status block, got:\n%s", f.issues[31].Body)
	}
	if !strings.Contains(f.issues[31].Body, "Fix the bug.") {
		t.Errorf("original body should survive stripping, got:\n%s", f.issues[31].Body)
	}
}

// TestSyncTimelineSectionRefreshesStaleWaitStateBlock: an open issue that
// previously had a wait-state note but now reports no events (e.g. the loop
// was reset) keeps the block — per the #591 contract an open issue always
// carries the "Current state:" line — but its content is refreshed rather
// than left stale, and the block is force-topped to offset 0. With no
// loop/* label set the refreshed wording is the "won't process" note (#625).
func TestSyncTimelineSectionRefreshesStaleWaitStateBlock(t *testing.T) {
	f := newFake()
	f.add(17, "guettli", "open")
	f.issues[17].Body = "feature\n\n<!-- agentloop:waitstate -->\nstale\n<!-- /agentloop:waitstate -->\n"

	r := newRunner(t, f, stub(t, "true"))
	r.Now = func() time.Time { return time.Date(2026, 6, 26, 12, 30, 0, 0, time.UTC) }

	if err := r.syncTimelineSection(context.Background(), f.issues[17]); err != nil {
		t.Fatalf("syncTimelineSection: %v", err)
	}
	body := f.issues[17].Body
	if !strings.HasPrefix(body, "<!-- agentloop:waitstate -->") {
		t.Errorf("wait-state block should remain at the top of an open issue, got:\n%s", body)
	}
	if strings.Contains(body, "stale") {
		t.Errorf("stale content should have been refreshed, got:\n%s", body)
	}
	if !strings.Contains(body, "won't process") || !strings.Contains(body, "`loop/…` label") {
		t.Errorf("expected the won't-process wording naming the loop/… label, got:\n%s", body)
	}
}

// TestSyncTimelineSectionWaitForDependsOn covers the specialisation
// listed in #537: when the agentloop:waiting block is already present on
// the body (the dependency-waiting flow upserts it earlier in the tick)
// and the trailing segment classifies as WaitForAgent, the top-of-issue
// note reads "waiting for depends-on issue #N" instead of the generic
// "waiting for agent" chip. The blocking issue numbers are lifted from the
// waiting block so the reader can click through to them (#862).
func TestSyncTimelineSectionWaitForDependsOn(t *testing.T) {
	f := newFake()
	f.add(19, "guettli", "open", "loop/plan")
	f.issues[19].Body = "Feature.\n\n<!-- agentloop:waiting -->\n## agentloop\n\n⏳ blocked\n\n- #42 (open)\n- #7 (open)\n<!-- /agentloop:waiting -->\n"

	r := newRunner(t, f, stub(t, "true"))
	r.Now = func() time.Time { return time.Date(2026, 6, 26, 12, 30, 0, 0, time.UTC) }
	f.labelEvents[19] = []tracker.LabelEvent{
		{Name: "loop/plan", Action: tracker.LabelActionLabeled, CreatedAt: time.Date(2026, 6, 26, 12, 0, 0, 0, time.UTC)},
	}

	if err := r.syncTimelineSection(context.Background(), f.issues[19]); err != nil {
		t.Fatalf("syncTimelineSection: %v", err)
	}
	body := f.issues[19].Body
	// The waiting block lists #7 and #42; the top note repeats them in
	// ascending order so GitHub can auto-link each reference.
	if !strings.Contains(body, "💤 waiting for depends-on issues #7, #42") {
		t.Errorf("expected the depends-on specialisation to name the blocking issues, got:\n%s", body)
	}
}

// TestSyncTimelineSectionWritesWaitStateOnEmptyOpenIssue: an open issue with
// no events, no loop/* label and no existing block still gets the wait-state
// block written on the first sync — with the "won't process" wording that
// tells the reporter agentloop is not going to work on the issue until a
// loop/* label is set (#591, #625). A second sync against the now
// byte-identical body makes no further write, so the steady state stays
// cheap.
func TestSyncTimelineSectionWritesWaitStateOnEmptyOpenIssue(t *testing.T) {
	f := newFake()
	f.add(11, "guettli", "open")
	f.issues[11].Body = "nothing to see"

	r := newRunner(t, f, stub(t, "true"))
	r.Now = func() time.Time { return time.Date(2026, 6, 26, 12, 30, 0, 0, time.UTC) }

	if err := r.syncTimelineSection(context.Background(), f.issues[11]); err != nil {
		t.Fatalf("syncTimelineSection: %v", err)
	}
	body := f.issues[11].Body
	if !strings.HasPrefix(body, "<!-- agentloop:waitstate -->") {
		t.Errorf("open issue should get the wait-state block at the top, got:\n%s", body)
	}
	if !strings.Contains(body, "won't process") || !strings.Contains(body, "`loop/…` label") {
		t.Errorf("expected the won't-process wording naming the loop/… label, got:\n%s", body)
	}
	if got := f.bodyUpdates[11]; got != 1 {
		t.Fatalf("expected exactly one UpdateIssueBody call, got %d", got)
	}
	// Second sync: body is byte-identical, so no further write.
	if err := r.syncTimelineSection(context.Background(), f.issues[11]); err != nil {
		t.Fatalf("syncTimelineSection (second): %v", err)
	}
	if got := f.bodyUpdates[11]; got != 1 {
		t.Errorf("second sync must not write again, got %d total", got)
	}
}

// TestSyncTimelineSectionWaitStateForUnknownAuthor: an open issue whose
// author is not in the configured usernames/botUsernames allowlist gets the
// wait-state block written with wording that names the author verdict —
// #872: the earlier "won't process because no loop/… label" note would be
// misleading here, because adding a loop/* label later would not change the
// author verdict.
func TestSyncTimelineSectionWaitStateForUnknownAuthor(t *testing.T) {
	f := newFake()
	f.add(23, "stranger", "open", "loop/plan")
	f.issues[23].Body = "Feature.\n"

	r := newRunner(t, f, stub(t, "true"))
	r.Now = func() time.Time { return time.Date(2026, 6, 26, 12, 30, 0, 0, time.UTC) }

	if err := r.syncTimelineSection(context.Background(), f.issues[23]); err != nil {
		t.Fatalf("syncTimelineSection: %v", err)
	}
	body := f.issues[23].Body
	if !strings.HasPrefix(body, "<!-- agentloop:waitstate -->") {
		t.Errorf("open issue should get the wait-state block at the top, got:\n%s", body)
	}
	if !strings.Contains(body, "won't process") || !strings.Contains(body, "`usernames` allowlist") {
		t.Errorf("expected the won't-process wording naming the usernames allowlist, got:\n%s", body)
	}
	if strings.Contains(body, "`loop/…` label") {
		t.Errorf("must not blame the loop/… label when the author is the real reason, got:\n%s", body)
	}
}

// TestSyncTimelineSectionNoChurnAsClockAdvances is the sync-level regression
// guard for #665: an open issue that already carries a timeline block must not
// be rewritten just because wall-clock time passed. The trailing segment ends
// at "now", so before the fix its Duration cell grew every tick and forced a
// PATCH (plus a follow-up GET) on every poll — the single largest source of
// forge API traffic. With the "ongoing" placeholder the body is byte-stable
// between events, so a second sync at a later "now" makes no write.
func TestSyncTimelineSectionNoChurnAsClockAdvances(t *testing.T) {
	f := newFake()
	f.add(21, "guettli", "open", "loop/code")
	f.issues[21].Body = "Feature foo.\n"
	f.labelEvents[21] = []tracker.LabelEvent{
		{Name: "loop/code", Action: tracker.LabelActionLabeled, CreatedAt: time.Date(2026, 6, 26, 12, 0, 0, 0, time.UTC)},
	}

	r := newRunner(t, f, stub(t, "true"))
	now := time.Date(2026, 6, 26, 12, 5, 0, 0, time.UTC)
	r.Now = func() time.Time { return now }

	if err := r.syncTimelineSection(context.Background(), f.issues[21]); err != nil {
		t.Fatalf("syncTimelineSection (first): %v", err)
	}
	if got := f.bodyUpdates[21]; got != 1 {
		t.Fatalf("expected exactly one UpdateIssueBody call on first sync, got %d", got)
	}
	if !strings.Contains(f.issues[21].Body, "<!-- agentloop:timeline -->") {
		t.Fatalf("first sync should have written the timeline block:\n%s", f.issues[21].Body)
	}

	// Advance the clock well past the trailing segment's start, then sync
	// again with no new events. The rendered body must be byte-identical, so
	// no second write happens.
	now = now.Add(3 * time.Hour)
	if err := r.syncTimelineSection(context.Background(), f.issues[21]); err != nil {
		t.Fatalf("syncTimelineSection (second): %v", err)
	}
	if got := f.bodyUpdates[21]; got != 1 {
		t.Errorf("clock advance must not rewrite the body, got %d total writes", got)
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
// survive repeated refresh calls — neither the second syncTimelineSection
// pass nor the syncIssueUILink that runs alongside it may wipe the block.
// Regression cover for the ordering decision in refreshAndSummarize (issue
// #502).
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
