package loop

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/tracker"
)

// TestResolveMultiLoopForwardOrdering covers issue #245's natural case: an
// issue that ended up with both loop/plan-done (older) and loop/code (newer)
// because the plan flow finished and a human added the code InputLabel. With
// the timeline available, the OutputLabel is confirmed stale and dropped, and
// the live label survives.
func TestResolveMultiLoopForwardOrdering(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-done", "loop/code")
	t0 := time.Date(2026, 6, 9, 10, 0, 0, 0, time.UTC)
	f.labelEvents[1] = []tracker.LabelEvent{
		{Name: "loop/plan-done", Action: tracker.LabelActionLabeled, CreatedAt: t0},
		{Name: "loop/code", Action: tracker.LabelActionLabeled, CreatedAt: t0.Add(5 * time.Minute)},
	}
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{planPrompt(), codePrompt()}
	r.stats = newTickStats()

	if err := r.resolveMultiLoop(context.Background()); err != nil {
		t.Fatalf("resolveMultiLoop: %v", err)
	}

	got := labelsOf(f, 1)
	if contains(got, "loop/plan-done") {
		t.Fatalf("loop/plan-done was not dropped: %v", got)
	}
	if !contains(got, "loop/code") {
		t.Fatalf("loop/code was not preserved: %v", got)
	}
	if r.stats.autoCleaned != 1 {
		t.Errorf("autoCleaned counter = %d, want 1", r.stats.autoCleaned)
	}
	if r.stats.quarantined != 0 {
		t.Errorf("quarantined counter = %d, want 0", r.stats.quarantined)
	}
	if len(f.comments[1]) == 0 || !strings.Contains(f.comments[1][0], "loop/plan-done") {
		t.Errorf("expected an auto-clean note mentioning loop/plan-done, got %v", f.comments[1])
	}
}

// TestResolveMultiLoopReverseOrdering covers the safety case from issue #245:
// loop/code was set BEFORE loop/plan-done, so the OutputLabel is the
// freshly-applied marker. The sweep must NOT drop it; instead the issue is
// quarantined to NeedSupervisor.
func TestResolveMultiLoopReverseOrdering(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-done", "loop/code")
	t0 := time.Date(2026, 6, 9, 10, 0, 0, 0, time.UTC)
	f.labelEvents[1] = []tracker.LabelEvent{
		{Name: "loop/code", Action: tracker.LabelActionLabeled, CreatedAt: t0},
		{Name: "loop/plan-done", Action: tracker.LabelActionLabeled, CreatedAt: t0.Add(5 * time.Minute)},
	}
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{planPrompt(), codePrompt()}
	r.stats = newTickStats()

	if err := r.resolveMultiLoop(context.Background()); err != nil {
		t.Fatalf("resolveMultiLoop: %v", err)
	}

	got := labelsOf(f, 1)
	if !contains(got, "loop/plan-done") {
		t.Fatalf("freshly-set loop/plan-done was clobbered: %v", got)
	}
	if !contains(got, "loop/code") {
		t.Fatalf("loop/code was unexpectedly removed: %v", got)
	}
	if !contains(got, SupervisorLabel) {
		t.Fatalf("issue was not quarantined to NeedSupervisor: %v", got)
	}
	if r.stats.quarantined != 1 {
		t.Errorf("quarantined counter = %d, want 1", r.stats.quarantined)
	}
	if r.stats.autoCleaned != 0 {
		t.Errorf("autoCleaned counter = %d, want 0", r.stats.autoCleaned)
	}
}

// TestResolveMultiLoopEqualTimestampsQuarantine covers the edge case where
// loop/plan-done and loop/code carry the same labeled-at timestamp. We cannot
// prove the OutputLabel is stale, so the safe default is to NOT drop it —
// quarantine wins.
func TestResolveMultiLoopEqualTimestampsQuarantine(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-done", "loop/code")
	t0 := time.Date(2026, 6, 9, 10, 0, 0, 0, time.UTC)
	f.labelEvents[1] = []tracker.LabelEvent{
		{Name: "loop/plan-done", Action: tracker.LabelActionLabeled, CreatedAt: t0},
		{Name: "loop/code", Action: tracker.LabelActionLabeled, CreatedAt: t0},
	}
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{planPrompt(), codePrompt()}
	r.stats = newTickStats()

	if err := r.resolveMultiLoop(context.Background()); err != nil {
		t.Fatalf("resolveMultiLoop: %v", err)
	}

	got := labelsOf(f, 1)
	if !contains(got, "loop/plan-done") {
		t.Fatalf("equal-timestamp OutputLabel was clobbered: %v", got)
	}
	if !contains(got, SupervisorLabel) {
		t.Fatalf("equal-timestamp issue was not quarantined: %v", got)
	}
	if r.stats.quarantined != 1 {
		t.Errorf("quarantined counter = %d, want 1", r.stats.quarantined)
	}
}

// TestResolveMultiLoopUnsupportedFallback covers forges that do not expose
// per-label timestamps (Gitea/Forgejo/GitLab today). When
// ListIssueLabelEvents returns ErrLabelTimingUnsupported the sweep falls back
// to the established behaviour: drop stale OutputLabels and keep the live
// label, no quarantine.
func TestResolveMultiLoopUnsupportedFallback(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-done", "loop/code")
	f.labelEventsErr[1] = tracker.ErrLabelTimingUnsupported
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{planPrompt(), codePrompt()}
	r.stats = newTickStats()

	if err := r.resolveMultiLoop(context.Background()); err != nil {
		t.Fatalf("resolveMultiLoop: %v", err)
	}

	got := labelsOf(f, 1)
	if contains(got, "loop/plan-done") {
		t.Fatalf("loop/plan-done was not dropped on unsupported forge: %v", got)
	}
	if !contains(got, "loop/code") {
		t.Fatalf("loop/code was not preserved on unsupported forge: %v", got)
	}
	if contains(got, SupervisorLabel) {
		t.Fatalf("unsupported forge must not quarantine: %v", got)
	}
	if r.stats.autoCleaned != 1 {
		t.Errorf("autoCleaned counter = %d, want 1 (fallback)", r.stats.autoCleaned)
	}
}

// TestResolveMultiLoopTimelineErrorPropagates covers the case where the
// timeline lookup itself fails with something other than
// ErrLabelTimingUnsupported (rate limit, network blip, ...). The sweep must
// surface that error so the next tick retries instead of silently clobbering
// a fresh marker.
func TestResolveMultiLoopTimelineErrorPropagates(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-done", "loop/code")
	wantErr := errors.New("boom: network error")
	f.labelEventsErr[1] = wantErr
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{planPrompt(), codePrompt()}

	err := r.resolveMultiLoop(context.Background())
	if err == nil {
		t.Fatal("resolveMultiLoop should return the timeline error")
	}
	if !strings.Contains(err.Error(), "boom") {
		t.Fatalf("expected wrapped boom error, got %v", err)
	}
	got := labelsOf(f, 1)
	if !contains(got, "loop/plan-done") || !contains(got, "loop/code") {
		t.Fatalf("labels should be untouched on timeline failure, got %v", got)
	}
	if contains(got, SupervisorLabel) {
		t.Fatalf("issue must not be quarantined on a transient error, got %v", got)
	}
}

// TestResolveMultiLoopUsesLatestLabeledEvent covers the "labelled, unlabelled,
// re-labelled" history: only the most recent "labeled" event for each label
// drives the ordering decision, so a fresh re-application of loop/plan-done
// is treated as fresh even if it sits next to an even older first
// application.
func TestResolveMultiLoopUsesLatestLabeledEvent(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-done", "loop/code")
	t0 := time.Date(2026, 6, 9, 10, 0, 0, 0, time.UTC)
	f.labelEvents[1] = []tracker.LabelEvent{
		// Old plan-done, then unlabel, then re-labeled AFTER loop/code.
		{Name: "loop/plan-done", Action: tracker.LabelActionLabeled, CreatedAt: t0},
		{Name: "loop/code", Action: tracker.LabelActionLabeled, CreatedAt: t0.Add(time.Minute)},
		{Name: "loop/plan-done", Action: tracker.LabelActionUnlabeled, CreatedAt: t0.Add(2 * time.Minute)},
		{Name: "loop/plan-done", Action: tracker.LabelActionLabeled, CreatedAt: t0.Add(3 * time.Minute)},
	}
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{planPrompt(), codePrompt()}
	r.stats = newTickStats()

	if err := r.resolveMultiLoop(context.Background()); err != nil {
		t.Fatalf("resolveMultiLoop: %v", err)
	}

	got := labelsOf(f, 1)
	if !contains(got, "loop/plan-done") {
		t.Fatalf("freshly re-labeled loop/plan-done was clobbered: %v", got)
	}
	if !contains(got, SupervisorLabel) {
		t.Fatalf("fresh re-label case must quarantine, got %v", got)
	}
}

// TestResolveMultiLoopAllOutputsDroppedWithoutTimeline covers the historical
// "two OutputLabels and nothing else" case: there is no live label to anchor
// the comparison, so the sweep keeps its pre-timing behaviour of dropping
// both labels — independent of what the timeline says.
func TestResolveMultiLoopAllOutputsDroppedWithoutTimeline(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-done", "loop/code-done")
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{planPrompt(), codePrompt()}
	r.stats = newTickStats()

	if err := r.resolveMultiLoop(context.Background()); err != nil {
		t.Fatalf("resolveMultiLoop: %v", err)
	}

	got := labelsOf(f, 1)
	for _, l := range got {
		if strings.HasPrefix(l, "loop/") {
			t.Fatalf("all-OutputLabels case should leave no loop/* labels, got %v", got)
		}
	}
	if r.stats.autoCleaned != 1 {
		t.Errorf("autoCleaned counter = %d, want 1", r.stats.autoCleaned)
	}
}

// TestResolveMultiLoopIdempotentInForwardCase covers idempotency: a second
// sweep over a now-single-labelled issue is a no-op (no new comment, no new
// stat bump). Guards against duplicate notes when resolveMultiLoop runs every
// tick.
func TestResolveMultiLoopIdempotentInForwardCase(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-done", "loop/code")
	t0 := time.Date(2026, 6, 9, 10, 0, 0, 0, time.UTC)
	f.labelEvents[1] = []tracker.LabelEvent{
		{Name: "loop/plan-done", Action: tracker.LabelActionLabeled, CreatedAt: t0},
		{Name: "loop/code", Action: tracker.LabelActionLabeled, CreatedAt: t0.Add(time.Minute)},
	}
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{planPrompt(), codePrompt()}
	r.stats = newTickStats()

	if err := r.resolveMultiLoop(context.Background()); err != nil {
		t.Fatalf("resolveMultiLoop first pass: %v", err)
	}
	commentsAfterFirst := len(f.comments[1])

	// Re-run with a fresh stats counter to assert nothing further happens.
	r.stats = newTickStats()
	if err := r.resolveMultiLoop(context.Background()); err != nil {
		t.Fatalf("resolveMultiLoop second pass: %v", err)
	}
	if r.stats.autoCleaned != 0 || r.stats.quarantined != 0 {
		t.Errorf("second pass stats: autoCleaned=%d quarantined=%d, want both 0",
			r.stats.autoCleaned, r.stats.quarantined)
	}
	if len(f.comments[1]) != commentsAfterFirst {
		t.Errorf("second pass posted %d extra comments, want 0",
			len(f.comments[1])-commentsAfterFirst)
	}
}
