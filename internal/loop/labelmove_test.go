package loop

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/lock"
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

// TestMoveLoopLabelFailsWhenLiveReadFails: a failed pre-move live read fails
// the move instead of writing the full label set from the stale snapshot — that
// write is the clobber of issue #1492 — and leaves the labels untouched, so the
// next tick retries against a fresh read.
func TestMoveLoopLabelFailsWhenLiveReadFails(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan")
	f.getIssueLiveErr = errors.New("boom")
	r := newRunner(t, f, "")
	p := planPrompt()
	r.Repo.Prompts = []*config.Prompt{p, codePrompt()}
	r.stats = newTickStats()

	err := r.moveLoopLabel(context.Background(), p, *f.issues[1], p.InProcessLabel)
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("moveLoopLabel error = %v, want the live-read failure", err)
	}
	if got := labelsOf(f, 1); contains(got, "loop/plan-in-process") || !contains(got, "loop/plan") {
		t.Fatalf("a failed live read must not move the issue, labels = %v", got)
	}
	if len(f.comments[1]) != 0 {
		t.Errorf("no comment may describe a move that did not happen, got %v", f.comments[1])
	}
}

// TestRateLimitRequeueKeepsQueueAndLateLabel covers a finish-side failure exit
// (issue #1492 review): the re-plan runs with loop/code parked and hits the
// rate limit. The issue goes back to loop/plan for a retry, and that retry's
// finish still owes the handoff — so the queue survives the per-run cleanup —
// and automerge, added after the tick listed the issue, survives the write.
func TestRateLimitRequeueKeepsQueueAndLateLabel(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	p := planPrompt()
	r.Repo.Prompts = []*config.Prompt{p, codePrompt()}
	r.stats = newTickStats()

	if err := r.store(1).Set(queuedNextLabelKey, "loop/code"); err != nil {
		t.Fatal(err)
	}
	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "node"}); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(1).CreateRun(now())
	if err != nil {
		t.Fatal(err)
	}
	out := `{"jsonrpc":"2.0","id":"1","error":{"code":-32603,"message":"Internal error: You're out of extra usage · resets 1pm (UTC)","data":{"errorKind":"rate_limit"}}}` + "\n"
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}

	stale := *f.issues[1]
	f.issues[1].Labels = toLabels([]string{"loop/plan-in-process", "automerge"})

	if err := r.finishOne(context.Background(), p, stale); err != nil {
		t.Fatalf("finishOne: %v", err)
	}

	got := labelsOf(f, 1)
	if !contains(got, "loop/plan") || contains(got, "loop/plan-in-process") {
		t.Fatalf("a rate-limited run must be requeued to loop/plan, labels = %v", got)
	}
	if !contains(got, "automerge") {
		t.Fatalf("a label added after the listing must survive the requeue: %v", got)
	}
	if v, ok, _ := r.store(1).Get(queuedNextLabelKey); !ok || v != "loop/code" {
		t.Fatalf("the parked handoff must survive a requeue: queuedNextLabelKey = (%q, %v)", v, ok)
	}
}

// TestFailNamesDroppedQueueAndKeepsLateLabel: an escalation computes its label
// set from a live read, and since it clears a parked handoff it says so.
func TestFailNamesDroppedQueueAndKeepsLateLabel(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{planPrompt(), codePrompt()}
	r.stats = newTickStats()

	if err := r.store(1).Set(queuedNextLabelKey, "loop/code"); err != nil {
		t.Fatal(err)
	}
	stale := *f.issues[1]
	f.issues[1].Labels = toLabels([]string{"loop/plan-in-process", "automerge"})

	if err := r.fail(context.Background(), stale, "agentloop: boom"); err != nil {
		t.Fatalf("fail: %v", err)
	}

	got := labelsOf(f, 1)
	if !contains(got, SupervisorLabel) || !contains(got, "loop/plan") {
		t.Fatalf("fail must escalate and revert to loop/plan, labels = %v", got)
	}
	if !contains(got, "automerge") {
		t.Fatalf("a label added after the listing must survive the escalation: %v", got)
	}
	if len(f.comments[1]) != 1 || !strings.Contains(f.comments[1][0], "queued transition to loop/code was dropped") {
		t.Fatalf("the escalation note must name the dropped handoff, comments = %v", f.comments[1])
	}
	if _, ok, _ := r.store(1).Get(queuedNextLabelKey); ok {
		t.Fatal("an escalation clears the parked handoff")
	}
}

// TestQueueShapeKeepsFirstQueuedLabel: resolveMultiLoop finding a second
// handoff while one is already parked must not overwrite it (first wins), and
// its full-replace label write comes from a live read.
func TestQueueShapeKeepsFirstQueuedLabel(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-in-process", "loop/review")
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{planPrompt(), codePrompt(), reviewPrompt()}
	r.stats = newTickStats()

	if err := r.store(1).Set(queuedNextLabelKey, "loop/plan"); err != nil {
		t.Fatal(err)
	}
	stale := *f.issues[1]
	f.issues[1].Labels = toLabels([]string{"loop/code-in-process", "loop/review", "automerge"})

	if err := r.resolveMultiLoopOne(context.Background(), stale, r.outputLabelSet()); err != nil {
		t.Fatalf("resolveMultiLoopOne: %v", err)
	}

	if v, _, _ := r.store(1).Get(queuedNextLabelKey); v != "loop/plan" {
		t.Fatalf("the first queued label must win, queuedNextLabelKey = %q", v)
	}
	got := labelsOf(f, 1)
	if contains(got, "loop/review") || !contains(got, "loop/code-in-process") {
		t.Fatalf("the second handoff label must be dropped, labels = %v", got)
	}
	if !contains(got, "automerge") {
		t.Fatalf("a label added after the listing must survive: %v", got)
	}
	if len(f.comments[1]) != 1 || !strings.Contains(f.comments[1][0], "loop/review was ignored") {
		t.Fatalf("expected an ignored-label note, got %v", f.comments[1])
	}
}

// TestParkedQueueSurvivesFailedApply: when the sweep's move fails, the queue
// stays parked for the next tick and no comment claims it was applied.
func TestParkedQueueSurvivesFailedApply(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-questions")
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{planPromptWithQuestions(), codePrompt()}
	r.stats = newTickStats()
	r.tickStart = r.now().Add(time.Hour)

	if err := r.store(1).Set(queuedNextLabelKey, "loop/code"); err != nil {
		t.Fatal(err)
	}
	f.getIssueLiveErr = errors.New("boom")

	if err := r.applyParkedQueueOne(context.Background(), *f.issues[1]); err == nil {
		t.Fatal("applyParkedQueueOne must surface the failed move")
	}
	if v, ok, _ := r.store(1).Get(queuedNextLabelKey); !ok || v != "loop/code" {
		t.Fatalf("a failed apply must leave the queue parked: (%q, %v)", v, ok)
	}
	if len(f.comments[1]) != 0 {
		t.Fatalf("no comment may claim a handoff that did not happen, got %v", f.comments[1])
	}
}
