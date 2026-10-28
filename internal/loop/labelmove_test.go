package loop

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/guettli/agentloop/internal/config"
)

// TestStartOneParksLabelAddedMidTick covers the start-side of issue #1492: the
// tick listed the issue on loop/plan, a human added loop/code while the clone
// was being prepared, and the input -> in-process move would have erased it.
// The label is parked as a handoff instead.
func TestStartOneParksLabelAddedMidTick(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan")
	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	p := planPrompt()
	r.Repo.Prompts = []*config.Prompt{p, codePrompt()}
	r.stats = newTickStats()

	stale := *f.issues[1]
	f.issues[1].Labels = toLabels([]string{"loop/plan", "loop/code", "automerge"})

	if err := r.startOne(context.Background(), p, stale, nil); err != nil {
		t.Fatalf("startOne: %v", err)
	}

	got := labelsOf(f, 1)
	if !contains(got, "loop/plan-in-process") {
		t.Fatalf("startOne should move the issue to in-process, labels = %v", got)
	}
	if contains(got, "loop/code") {
		t.Fatalf("the queued label should be parked, not left on the issue: %v", got)
	}
	if !contains(got, "automerge") {
		t.Fatalf("a non-loop label added in the race window must survive: %v", got)
	}
	if v, ok, _ := r.store(1).Get(queuedNextLabelKey); !ok || v != "loop/code" {
		t.Fatalf("queuedNextLabelKey = (%q, %v), want (\"loop/code\", true)", v, ok)
	}
}

// TestMoveLoopLabelNotesNonQueueableDrop covers the "no silent drops" half of
// the issue: a loop/* label that is nobody's InputLabel cannot be queued, so the
// move proceeds — but the dropped label is named in a comment, because a silent
// drop leaves the issue looking finished with nobody to tell.
func TestMoveLoopLabelNotesNonQueueableDrop(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan", "loop/triage-done")
	r := newRunner(t, f, "")
	p := planPrompt()
	r.Repo.Prompts = []*config.Prompt{p, codePrompt()}
	r.stats = newTickStats()

	if err := r.moveLoopLabel(context.Background(), p, *f.issues[1], p.InProcessLabel); err != nil {
		t.Fatalf("moveLoopLabel: %v", err)
	}

	got := labelsOf(f, 1)
	if !contains(got, "loop/plan-in-process") || len(loopLabels(*f.issues[1])) != 1 {
		t.Fatalf("the move should still have happened, labels = %v", got)
	}
	if len(f.comments[1]) != 1 || !strings.Contains(f.comments[1][0], "dropped label loop/triage-done") {
		t.Fatalf("expected a comment naming the dropped label, got %v", f.comments[1])
	}
	if r.stats.labelDropNoted != 1 {
		t.Errorf("labelDropNoted counter = %d, want 1", r.stats.labelDropNoted)
	}
	if _, ok, _ := r.store(1).Get(queuedNextLabelKey); ok {
		t.Fatal("a non-queueable label must not be parked as a handoff")
	}
}

// TestMoveLoopLabelKeepsFirstQueuedLabel covers the "one handoff per issue"
// decision: with loop/code already parked, a second competing InputLabel is
// reported as ignored and the parked label is left untouched, so the maintainer
// learns which of the two is actually queued.
func TestMoveLoopLabelKeepsFirstQueuedLabel(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan", "loop/review")
	r := newRunner(t, f, "")
	p := planPrompt()
	r.Repo.Prompts = []*config.Prompt{p, codePrompt(), prReviewPrompt()}
	r.stats = newTickStats()

	if err := r.store(1).Set(queuedNextLabelKey, "loop/code"); err != nil {
		t.Fatal(err)
	}

	if err := r.moveLoopLabel(context.Background(), p, *f.issues[1], p.InProcessLabel); err != nil {
		t.Fatalf("moveLoopLabel: %v", err)
	}

	if v, ok, _ := r.store(1).Get(queuedNextLabelKey); !ok || v != "loop/code" {
		t.Fatalf("the first queued label must win: queuedNextLabelKey = (%q, %v)", v, ok)
	}
	if len(f.comments[1]) != 1 || !strings.Contains(f.comments[1][0], "loop/review was ignored") {
		t.Fatalf("expected an ignored-label note, got %v", f.comments[1])
	}
	if r.stats.queuedTransition != 0 {
		t.Errorf("queuedTransition counter = %d, want 0 (nothing new was queued)", r.stats.queuedTransition)
	}
}

// TestMoveLoopLabelFallsBackWhenLiveReadFails: a forge hiccup on the pre-move
// live read must not block the transition — a stuck label move is worse than a
// possible clobber — so the move proceeds from the caller's snapshot and the
// fallback is counted, making "clobbering was possible" visible in the tick log.
func TestMoveLoopLabelFallsBackWhenLiveReadFails(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan")
	f.getIssueLiveErr = errors.New("boom")
	r := newRunner(t, f, "")
	p := planPrompt()
	r.Repo.Prompts = []*config.Prompt{p, codePrompt()}
	r.stats = newTickStats()

	if err := r.moveLoopLabel(context.Background(), p, *f.issues[1], p.InProcessLabel); err != nil {
		t.Fatalf("moveLoopLabel: %v", err)
	}

	if got := labelsOf(f, 1); !contains(got, "loop/plan-in-process") {
		t.Fatalf("the move must happen even when the live read failed, labels = %v", got)
	}
	if f.getIssueLiveCalls != 1 {
		t.Errorf("GetIssueLive calls = %d, want 1", f.getIssueLiveCalls)
	}
	if r.stats.labelReadFallback != 1 {
		t.Errorf("labelReadFallback counter = %d, want 1", r.stats.labelReadFallback)
	}
}
