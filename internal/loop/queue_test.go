package loop

import (
	"context"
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

// TestResolveMultiLoopQueuesAnswerAndAdvance covers issue #775's core case: a
// user answered the plan's questions (which flipped the issue to
// loop/plan-in-process) and then added loop/code to advance. The pair is one
// prompt's InProcessLabel plus the next prompt's InputLabel, so resolveMultiLoop
// queues the handoff instead of quarantining: the queued label is dropped from
// the issue, persisted in meta, and a note is posted.
func TestResolveMultiLoopQueuesAnswerAndAdvance(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process", "loop/code")
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{planPrompt(), codePrompt()}
	r.stats = newTickStats()

	if err := r.resolveMultiLoop(context.Background()); err != nil {
		t.Fatalf("resolveMultiLoop: %v", err)
	}

	got := labelsOf(f, 1)
	if !contains(got, "loop/plan-in-process") {
		t.Fatalf("in-process label should be preserved: %v", got)
	}
	if contains(got, "loop/code") {
		t.Fatalf("queued loop/code should be dropped from the labels: %v", got)
	}
	if contains(got, SupervisorLabel) {
		t.Fatalf("queued shape must not quarantine: %v", got)
	}
	if v, ok, _ := r.store(1).Get(queuedNextLabelKey); !ok || v != "loop/code" {
		t.Fatalf("queuedNextLabelKey = (%q, %v), want (\"loop/code\", true)", v, ok)
	}
	if r.stats.queuedTransition != 1 {
		t.Errorf("queuedTransition counter = %d, want 1", r.stats.queuedTransition)
	}
	if r.stats.quarantined != 0 {
		t.Errorf("quarantined counter = %d, want 0", r.stats.quarantined)
	}
	if len(f.comments[1]) == 0 || !strings.Contains(f.comments[1][0], "queued transition to loop/code") {
		t.Errorf("expected a queued-transition note, got %v", f.comments[1])
	}
}

// TestQueuedTransitionAppliedOnFinish covers the apply side: an issue queued as
// above finishes its plan run, and finishOne hands off directly to the queued
// label (loop/code) instead of the plan's OutputLabel, clearing the meta key.
func TestQueuedTransitionAppliedOnFinish(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{planPrompt(), codePrompt()}
	r.stats = newTickStats()

	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "node"}); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(1).CreateRun(now())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(successOutput("Plan updated.")), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.store(1).Set(queuedNextLabelKey, "loop/code"); err != nil {
		t.Fatal(err)
	}

	if err := r.finishOne(context.Background(), planPrompt(), *f.issues[1]); err != nil {
		t.Fatalf("finishOne: %v", err)
	}

	got := labelsOf(f, 1)
	if !contains(got, "loop/code") {
		t.Fatalf("queued transition not applied, labels = %v", got)
	}
	if contains(got, "loop/plan-done") || contains(got, "loop/plan-in-process") {
		t.Fatalf("finished run should not retain plan labels: %v", got)
	}
	if v, ok, _ := r.store(1).Get(queuedNextLabelKey); ok {
		t.Fatalf("queuedNextLabelKey should be cleared after apply, got %q", v)
	}
	if len(f.comments[1]) < 2 || !strings.Contains(f.comments[1][len(f.comments[1])-1], "applying the queued transition to loop/code") {
		t.Errorf("expected an applied-transition note, got %v", f.comments[1])
	}
}

// TestQueuedTransitionRevalidatesConfig covers the config-changed race: the
// queued label refers to a prompt that no longer exists by apply time, so
// finishOne falls back to the plan's OutputLabel and still clears the key.
func TestQueuedTransitionRevalidatesConfig(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	// Only the plan prompt is configured now: loop/code is nobody's InputLabel.
	r.Repo.Prompts = []*config.Prompt{planPrompt()}
	r.stats = newTickStats()

	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "node"}); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(1).CreateRun(now())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(successOutput("Plan updated.")), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.store(1).Set(queuedNextLabelKey, "loop/code"); err != nil {
		t.Fatal(err)
	}

	if err := r.finishOne(context.Background(), planPrompt(), *f.issues[1]); err != nil {
		t.Fatalf("finishOne: %v", err)
	}

	got := labelsOf(f, 1)
	if !contains(got, "loop/plan-done") {
		t.Fatalf("stale queue should fall back to OutputLabel, labels = %v", got)
	}
	if contains(got, "loop/code") {
		t.Fatalf("invalid queued label must not be applied: %v", got)
	}
	if v, ok, _ := r.store(1).Get(queuedNextLabelKey); ok {
		t.Fatalf("queuedNextLabelKey should be cleared even when invalid, got %q", v)
	}
}

// TestQueuedTransitionClearedOnEscalation covers the escalation path: a plan run
// that fails clears the queued key so a supervisor-triggered restart lands on
// the normal OutputLabel instead of firing a stale queue.
func TestQueuedTransitionClearedOnEscalation(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{planPrompt(), codePrompt()}

	if err := r.store(1).Set(queuedNextLabelKey, "loop/code"); err != nil {
		t.Fatal(err)
	}

	if err := r.fail(context.Background(), *f.issues[1], "boom"); err != nil {
		t.Fatalf("fail: %v", err)
	}

	if v, ok, _ := r.store(1).Get(queuedNextLabelKey); ok {
		t.Fatalf("queuedNextLabelKey should be cleared on escalation, got %q", v)
	}
	got := labelsOf(f, 1)
	if !contains(got, SupervisorLabel) {
		t.Fatalf("issue should be escalated to NeedSupervisor: %v", got)
	}
	// The in-process label reverts to its InputLabel so a supervisor clearing
	// NeedSupervisor auto-resumes the issue on the next tick.
	if !contains(got, "loop/plan") || contains(got, "loop/plan-in-process") {
		t.Fatalf("escalation should revert loop/plan-in-process to loop/plan: %v", got)
	}
}

// TestResolveMultiLoopReQueuedInputQuarantines covers test 4: an in-process
// label paired with the SAME prompt's own InputLabel (a re-queued input, not a
// declared next stage) is not the queue shape and is quarantined as before.
func TestResolveMultiLoopReQueuedInputQuarantines(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process", "loop/plan")
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{planPrompt(), codePrompt()}
	r.stats = newTickStats()

	if err := r.resolveMultiLoop(context.Background()); err != nil {
		t.Fatalf("resolveMultiLoop: %v", err)
	}

	got := labelsOf(f, 1)
	if !contains(got, SupervisorLabel) {
		t.Fatalf("re-queued own InputLabel should quarantine: %v", got)
	}
	if r.stats.quarantined != 1 {
		t.Errorf("quarantined counter = %d, want 1", r.stats.quarantined)
	}
	if r.stats.queuedTransition != 0 {
		t.Errorf("queuedTransition counter = %d, want 0", r.stats.queuedTransition)
	}
	if _, ok, _ := r.store(1).Get(queuedNextLabelKey); ok {
		t.Fatal("no queue should be persisted for the re-queued-input shape")
	}
}

// TestResolveMultiLoopTwoInputsQuarantines covers test 5: two InputLabels with
// no in-process label is not the queue shape (the user has not started
// anything), so it is quarantined as before.
func TestResolveMultiLoopTwoInputsQuarantines(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan", "loop/code")
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{planPrompt(), codePrompt()}
	r.stats = newTickStats()

	if err := r.resolveMultiLoop(context.Background()); err != nil {
		t.Fatalf("resolveMultiLoop: %v", err)
	}

	got := labelsOf(f, 1)
	if !contains(got, SupervisorLabel) {
		t.Fatalf("two InputLabels should quarantine: %v", got)
	}
	if r.stats.quarantined != 1 {
		t.Errorf("quarantined counter = %d, want 1", r.stats.quarantined)
	}
	if r.stats.queuedTransition != 0 {
		t.Errorf("queuedTransition counter = %d, want 0", r.stats.queuedTransition)
	}
}

// TestPollPRFeedbackRespectsQueue covers test 6, as narrowed by issue #1492:
// a queued transition must not spawn a SECOND upstream re-run behind the one
// that is already going, so a live lock suppresses the resume —
// pollPRFeedbackOne early-returns without resuming the session or bumping the
// feedback counter.
func TestPollPRFeedbackRespectsQueue(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-done")
	f.authoredComments[1] = []forges.Comment{
		{ID: 10, Author: forges.User{Login: "guettli"}, Body: "Here are my answers."},
	}
	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	p := planPromptWithPRFeedback()
	r.Repo.Prompts = []*config.Prompt{p, codePrompt()}

	// A queued handoff is pending: the user already committed to advancing.
	if err := r.store(1).Set(queuedNextLabelKey, "loop/code"); err != nil {
		t.Fatal(err)
	}
	// ... and a run is in flight, which is what makes the resume redundant.
	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "node"}); err != nil {
		t.Fatal(err)
	}

	if err := r.pollPRFeedbackOne(context.Background(), p, *f.issues[1]); err != nil {
		t.Fatalf("pollPRFeedbackOne: %v", err)
	}

	if _, ok, _ := r.store(1).Get(prFeedbackAttemptsKey); ok {
		t.Fatal("queued issue with a run in flight must not increment the PR-feedback counter")
	}
	if got := labelsOf(f, 1); !contains(got, "loop/plan-done") {
		t.Fatalf("queued issue should stay put, labels = %v", got)
	}
}

// TestPollPRFeedbackFoldsAnswersWithQueueParked is the other half of the #1492
// relaxation: a parked queue with NOTHING running must not suppress the
// answer-folding re-run. That re-run is the whole point of the documented flow
// ("post your answers, add loop/code") — suppressing it was what left #1490's
// answers unread while the issue sat on a terminal label.
func TestPollPRFeedbackFoldsAnswersWithQueueParked(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-questions")
	f.authoredComments[1] = []forges.Comment{
		{ID: 10, Author: forges.User{Login: "guettli"}, Body: "Here are my answers."},
	}
	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	p := planPromptWithQuestions()
	r.Repo.Prompts = []*config.Prompt{p, codePrompt()}
	r.stats = newTickStats()

	if err := r.store(1).Set(queuedNextLabelKey, "loop/code"); err != nil {
		t.Fatal(err)
	}

	if err := r.pollPRFeedbackOne(context.Background(), p, *f.issues[1]); err != nil {
		t.Fatalf("pollPRFeedbackOne: %v", err)
	}

	if got := labelsOf(f, 1); !contains(got, "loop/plan-in-process") {
		t.Fatalf("the answer comment should have started a re-plan, labels = %v", got)
	}
	if v, ok, _ := r.store(1).Get(queuedNextLabelKey); !ok || v != "loop/code" {
		t.Fatalf("the queue must survive the re-plan: queuedNextLabelKey = (%q, %v)", v, ok)
	}
}

// TestResolveMultiLoopQueuesQuestionsAndAdvance is issue #1492's "label lands
// before the answer-triggered re-plan" case: the issue still sits on
// loop/plan-questions (the answer comment has not flipped it to
// loop/plan-in-process yet) when loop/code arrives. That pair used to read as
// "stale OutputLabel + live InputLabel" and the answers lane was discarded;
// now it is recognised as the queue shape.
func TestResolveMultiLoopQueuesQuestionsAndAdvance(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-questions", "loop/code")
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{planPromptWithQuestions(), codePrompt()}
	r.stats = newTickStats()

	if err := r.resolveMultiLoop(context.Background()); err != nil {
		t.Fatalf("resolveMultiLoop: %v", err)
	}

	got := labelsOf(f, 1)
	if !contains(got, "loop/plan-questions") {
		t.Fatalf("the answers lane must stay live: %v", got)
	}
	if contains(got, "loop/code") {
		t.Fatalf("queued loop/code should be dropped from the labels: %v", got)
	}
	if contains(got, SupervisorLabel) {
		t.Fatalf("queued shape must not quarantine: %v", got)
	}
	if v, ok, _ := r.store(1).Get(queuedNextLabelKey); !ok || v != "loop/code" {
		t.Fatalf("queuedNextLabelKey = (%q, %v), want (\"loop/code\", true)", v, ok)
	}
	if r.stats.queuedTransition != 1 {
		t.Errorf("queuedTransition counter = %d, want 1", r.stats.queuedTransition)
	}
	if len(f.comments[1]) == 0 || !strings.Contains(f.comments[1][0], "queued transition to loop/code") {
		t.Errorf("expected a queued-transition note, got %v", f.comments[1])
	}
}

// TestPollPRFeedbackKeepsLabelAddedMidTick reproduces #1490 itself: the tick
// listed the issue while it carried only loop/plan-questions, the maintainer
// then added loop/code + automerge, and pollPRFeedbackOne moved the issue to
// loop/plan-in-process from that now-stale snapshot. The single full-label-set
// write erased both labels. Now the move reads the issue live, so loop/code is
// parked as a handoff and automerge survives.
func TestPollPRFeedbackKeepsLabelAddedMidTick(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-questions")
	f.authoredComments[1] = []forges.Comment{
		{ID: 10, Author: forges.User{Login: "guettli"}, Body: "Here are my answers."},
	}
	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	p := planPromptWithQuestions()
	r.Repo.Prompts = []*config.Prompt{p, codePrompt()}
	r.stats = newTickStats()

	// The snapshot this tick listed, captured before the race.
	stale := *f.issues[1]
	// The maintainer answers and advances, one second later.
	f.issues[1].Labels = toLabels([]string{"loop/plan-questions", "loop/code", "automerge"})

	if err := r.pollPRFeedbackOne(context.Background(), p, stale); err != nil {
		t.Fatalf("pollPRFeedbackOne: %v", err)
	}

	got := labelsOf(f, 1)
	if !contains(got, "loop/plan-in-process") {
		t.Fatalf("the answer comment should have started a re-plan, labels = %v", got)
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
	if r.stats.queuedTransition != 1 {
		t.Errorf("queuedTransition counter = %d, want 1", r.stats.queuedTransition)
	}
}

// TestRunQueuesAnswerAndAdvanceFromQuestions is the #1490 scenario through a
// whole tick, where the two defects met: resolveMultiLoop must park the handoff
// (rather than discard the answers lane), and the answer-triggered re-plan must
// still start behind it. One tick: the issue ends in loop/plan-in-process with
// loop/code parked and automerge intact.
func TestRunQueuesAnswerAndAdvanceFromQuestions(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-questions", "loop/code", "automerge")
	f.authoredComments[1] = []forges.Comment{
		{ID: 42, Author: forges.User{Login: "guettli"}, Body: "1. Which format?\n> JSON"},
	}
	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	r.Repo.Prompts = []*config.Prompt{planPromptWithQuestions(), codePrompt()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	got := labelsOf(f, 1)
	if !contains(got, "loop/plan-in-process") {
		t.Fatalf("the answer comment should have started the re-plan, labels = %v", got)
	}
	if contains(got, "loop/code") {
		t.Fatalf("the queued label should be parked, not left on the issue: %v", got)
	}
	if !contains(got, "automerge") {
		t.Fatalf("automerge must survive the transition: %v", got)
	}
	if contains(got, SupervisorLabel) {
		t.Fatalf("the documented flow must not escalate: %v", got)
	}
	if v, ok, _ := r.store(1).Get(queuedNextLabelKey); !ok || v != "loop/code" {
		t.Fatalf("queuedNextLabelKey = (%q, %v), want (\"loop/code\", true)", v, ok)
	}
}

// TestQueuedQuestionsTransitionAppliedOnFinish is the "during" ordering from
// loop/plan-questions: the queue is parked while the answer-folding re-plan
// runs, and the finished run hands off straight to loop/code.
func TestQueuedQuestionsTransitionAppliedOnFinish(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-questions", "loop/code")
	r := newRunner(t, f, "")
	p := planPromptWithQuestions()
	r.Repo.Prompts = []*config.Prompt{p, codePrompt()}
	r.stats = newTickStats()

	if err := r.resolveMultiLoop(context.Background()); err != nil {
		t.Fatalf("resolveMultiLoop: %v", err)
	}
	// The answer comment started the re-plan: the issue is in-process and the
	// run has just finished.
	if err := f.SetLabels(context.Background(), 1, []string{"loop/plan-in-process"}); err != nil {
		t.Fatal(err)
	}
	stageFinishedRun(t, r, 1, successOutput("Plan updated."))

	if err := r.finishOne(context.Background(), p, *f.issues[1]); err != nil {
		t.Fatalf("finishOne: %v", err)
	}

	got := labelsOf(f, 1)
	if !contains(got, "loop/code") {
		t.Fatalf("the queued handoff should have been applied, labels = %v", got)
	}
	if contains(got, "loop/plan-done") || contains(got, "loop/plan-questions") {
		t.Fatalf("finished run should not retain plan labels: %v", got)
	}
}

// TestParkedQueueAppliedWhenNothingLeftToRun is the "after" ordering and the
// deadlock guard in one: loop/code arrives on a loop/plan-questions issue with
// no pending answer comment, so no re-plan will ever run to apply the parked
// handoff. The sweep applies it on the next tick (the parking tick is left to
// the feedback lane) instead of leaving the issue parked forever.
func TestParkedQueueAppliedWhenNothingLeftToRun(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-questions", "loop/code")
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{planPromptWithQuestions(), codePrompt()}
	r.stats = newTickStats()
	r.tickStart = r.now()

	if err := r.resolveMultiLoop(context.Background()); err != nil {
		t.Fatalf("resolveMultiLoop: %v", err)
	}
	// Same tick: the answers may not be in the comment mirror yet, so the
	// feedback lane gets one more tick to fold them in before the sweep fires.
	if err := r.applyParkedQueues(context.Background()); err != nil {
		t.Fatalf("applyParkedQueues: %v", err)
	}
	if got := labelsOf(f, 1); contains(got, "loop/code") {
		t.Fatalf("a queue parked this tick must not be applied by the same tick's sweep, labels = %v", got)
	}

	r.tickStart = r.now().Add(time.Second)
	if err := r.applyParkedQueues(context.Background()); err != nil {
		t.Fatalf("applyParkedQueues: %v", err)
	}

	got := labelsOf(f, 1)
	if !contains(got, "loop/code") {
		t.Fatalf("a parked queue with nothing left to run must be applied, labels = %v", got)
	}
	if contains(got, "loop/plan-questions") {
		t.Fatalf("the questions label should be gone once the handoff fired: %v", got)
	}
	if _, ok, _ := r.store(1).Get(queuedNextLabelKey); ok {
		t.Fatal("queuedNextLabelKey should be cleared once applied")
	}
	if r.stats.labelRescued != 1 {
		t.Errorf("labelRescued counter = %d, want 1", r.stats.labelRescued)
	}
}

// TestParkedQueueNotAppliedWhileRunInFlight guards the other side of the sweep:
// a queue parked on an issue whose run is still in flight belongs to finishOne,
// so the sweep must leave it alone rather than racing the running agent.
func TestParkedQueueNotAppliedWhileRunInFlight(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-questions")
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{planPromptWithQuestions(), codePrompt()}
	r.stats = newTickStats()

	if err := r.store(1).Set(queuedNextLabelKey, "loop/code"); err != nil {
		t.Fatal(err)
	}
	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "node"}); err != nil {
		t.Fatal(err)
	}

	if err := r.applyParkedQueues(context.Background()); err != nil {
		t.Fatalf("applyParkedQueues: %v", err)
	}

	if got := labelsOf(f, 1); !contains(got, "loop/plan-questions") {
		t.Fatalf("issue with a run in flight should stay put, labels = %v", got)
	}
	if v, ok, _ := r.store(1).Get(queuedNextLabelKey); !ok || v != "loop/code" {
		t.Fatalf("the queue must survive for finishOne: queuedNextLabelKey = (%q, %v)", v, ok)
	}
}

// TestPlanDoneAdvancesWhenLabelAddedBeforeOrAfter covers both the "before" and
// the "after" ordering from loop/plan-done: the pair is a stale terminal marker
// plus a live InputLabel, which resolveMultiLoop auto-cleans — the issue ends up
// on loop/code either way (issue #36's behaviour, re-asserted here because
// issue #1492 reworked the surrounding code).
func TestPlanDoneAdvancesWhenLabelAddedBeforeOrAfter(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-done", "loop/code")
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{planPromptWithQuestions(), codePrompt()}
	r.stats = newTickStats()

	if err := r.resolveMultiLoop(context.Background()); err != nil {
		t.Fatalf("resolveMultiLoop: %v", err)
	}

	got := labelsOf(f, 1)
	if !contains(got, "loop/code") || contains(got, "loop/plan-done") {
		t.Fatalf("stale loop/plan-done should be dropped and loop/code kept, labels = %v", got)
	}
	if contains(got, SupervisorLabel) {
		t.Fatalf("this pair must not quarantine: %v", got)
	}
}

// TestFinishRescuesLabelAddedDuringRun is the "during" ordering's last window
// (issue #1492): loop/code landed after this tick's resolveMultiLoop had already
// walked the issue, so nothing parked it in meta. The finish write would have
// erased it and left the issue on loop/plan-done looking finished — exactly
// #1490's symptom. finishOne reads the issue live, sees the label and uses it as
// the target.
func TestFinishRescuesLabelAddedDuringRun(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{planPrompt(), codePrompt()}
	r.stats = newTickStats()

	stageFinishedRun(t, r, 1, successOutput("Plan updated."))

	// The snapshot finish() is working from, then the late label + automerge.
	stale := *f.issues[1]
	f.issues[1].Labels = toLabels([]string{"loop/plan-in-process", "loop/code", "automerge"})

	if err := r.finishOne(context.Background(), planPrompt(), stale); err != nil {
		t.Fatalf("finishOne: %v", err)
	}

	got := labelsOf(f, 1)
	if !contains(got, "loop/code") {
		t.Fatalf("the late label should be honoured as the finish target, labels = %v", got)
	}
	if contains(got, "loop/plan-done") {
		t.Fatalf("the default terminus must not clobber the late label: %v", got)
	}
	if !contains(got, "automerge") {
		t.Fatalf("a non-loop label added during the run must survive: %v", got)
	}
	if r.stats.labelRescued != 1 {
		t.Errorf("labelRescued counter = %d, want 1", r.stats.labelRescued)
	}
	if _, ok, _ := r.store(1).Get(queuedNextLabelKey); ok {
		t.Fatal("a rescued label is applied directly, not parked")
	}
}

// TestCIPassAppliesQueuedTransition covers the other finish boundary (issue
// #1492): a run that ends in the CI gate finishes for real when CI goes green,
// so the handoff holdForCI parked must be applied there too. Landing on
// OutputLabel instead would leave the issue looking finished with the queued
// stage never started.
func TestCIPassAppliesQueuedTransition(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-ci-pending")
	r := newRunner(t, f, "")
	p := codeWithCIGatePrompt()
	r.Repo.Prompts = []*config.Prompt{p, reviewPrompt()}
	r.stats = newTickStats()
	if err := r.store(1).Set(queuedNextLabelKey, "loop/review"); err != nil {
		t.Fatal(err)
	}

	if err := r.ciPassTo(context.Background(), p, *f.issues[1], ""); err != nil {
		t.Fatalf("ciPassTo: %v", err)
	}

	got := labelsOf(f, 1)
	if !contains(got, "loop/review") {
		t.Fatalf("the queued handoff should be honoured at CI pass, labels = %v", got)
	}
	if contains(got, "loop/code-done") || contains(got, "loop/code-ci-pending") {
		t.Fatalf("labels = %v, want only loop/review", got)
	}
	if _, ok, _ := r.store(1).Get(queuedNextLabelKey); ok {
		t.Fatal("queuedNextLabelKey should be cleared once applied")
	}
}

// TestCIPassHonoursLabelAddedDuringCIWait is the CI gate's version of the
// "during" ordering: the label arrived after holdForCI had already parked
// nothing, i.e. mid-CI-wait, so there is no meta entry to consume. The write
// that clears the gate must read it live and use it as the target.
func TestCIPassHonoursLabelAddedDuringCIWait(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-ci-pending")
	r := newRunner(t, f, "")
	p := codeWithCIGatePrompt()
	r.Repo.Prompts = []*config.Prompt{p, reviewPrompt()}
	r.stats = newTickStats()

	stale := *f.issues[1]
	f.issues[1].Labels = toLabels([]string{"loop/code-ci-pending", "loop/review", "automerge"})

	if err := r.ciPassTo(context.Background(), p, stale, ""); err != nil {
		t.Fatalf("ciPassTo: %v", err)
	}

	got := labelsOf(f, 1)
	if !contains(got, "loop/review") || contains(got, "loop/code-done") {
		t.Fatalf("the late label should be the CI-pass target, labels = %v", got)
	}
	if !contains(got, "automerge") {
		t.Fatalf("a non-loop label added during the CI wait must survive: %v", got)
	}
}

// TestFinishOneNotesLabelThatLostTheRace pins the finish boundary's clobber
// policy (issue #1492): two different InputLabels arrived during the run, only
// one can be the target, and the loser is named in a comment rather than parked.
// Parking it there would promise a handoff nothing is left to perform — the
// post-finish cleanup clears the queue key.
func TestFinishOneNotesLabelThatLostTheRace(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{planPrompt(), codePrompt(), reviewPrompt()}
	r.stats = newTickStats()

	stageFinishedRun(t, r, 1, successOutput("Plan updated."))

	stale := *f.issues[1]
	f.issues[1].Labels = toLabels([]string{"loop/plan-in-process", "loop/code", "loop/review"})

	if err := r.finishOne(context.Background(), planPrompt(), stale); err != nil {
		t.Fatalf("finishOne: %v", err)
	}

	if got := loopLabels(*f.issues[1]); len(got) != 1 || got[0] != "loop/code" {
		t.Fatalf("loop labels = %v, want only loop/code", got)
	}
	if r.stats.labelDropNoted != 1 {
		t.Errorf("labelDropNoted counter = %d, want 1", r.stats.labelDropNoted)
	}
	var noted bool
	for _, c := range f.comments[1] {
		if strings.Contains(c, "dropped label loop/review") {
			noted = true
		}
	}
	if !noted {
		t.Errorf("expected a comment naming the dropped loop/review, got %v", f.comments[1])
	}
}
