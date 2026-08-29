package loop

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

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

// TestPollPRFeedbackRespectsQueue covers test 6: once a transition is queued,
// a further comment must not spawn another upstream re-run — pollPRFeedbackOne
// early-returns without resuming the session or bumping the feedback counter.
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

	if err := r.pollPRFeedbackOne(context.Background(), p, *f.issues[1]); err != nil {
		t.Fatalf("pollPRFeedbackOne: %v", err)
	}

	if _, ok, _ := r.store(1).Get(prFeedbackAttemptsKey); ok {
		t.Fatal("queued issue must not increment the PR-feedback counter")
	}
	if _, ok, _ := lock.Read(r.lockPath(1)); ok {
		t.Fatal("queued issue must not resume the session")
	}
	if got := labelsOf(f, 1); !contains(got, "loop/plan-done") {
		t.Fatalf("queued issue should stay put, labels = %v", got)
	}
}
