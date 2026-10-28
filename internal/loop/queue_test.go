package loop

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	forges "github.com/git-pkgs/forge"
	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/lock"
	"github.com/guettli/agentloop/internal/tracker"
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

// TestPollPRFeedbackRespectsQueue covers the resume guard around a queued
// handoff (issue #775, revised by #1492). A run actually in flight suppresses
// the resume — a second upstream run behind the queued transition is never
// wanted. A parked queue on its own must NOT suppress it: folding the answers
// into the plan before the handoff is the whole point of queueing, and the
// unconditional early return meant the answers never reached the agent.
func TestPollPRFeedbackRespectsQueue(t *testing.T) {
	setup := func(t *testing.T) (*fakeTracker, *Runner, *config.Prompt) {
		t.Helper()
		f := newFake()
		f.add(1, "guettli", "open", "loop/plan-done")
		f.authoredComments[1] = []forges.Comment{
			{ID: 10, Author: forges.User{Login: "guettli"}, Body: "Here are my answers."},
		}
		r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
		r.stats = newTickStats()
		p := planPromptWithPRFeedback()
		r.Repo.Prompts = []*config.Prompt{p, codePrompt()}
		// A queued handoff is pending: the user already committed to advancing.
		if err := r.store(1).Set(queuedNextLabelKey, "loop/code"); err != nil {
			t.Fatal(err)
		}
		return f, r, p
	}

	t.Run("live run suppresses the resume", func(t *testing.T) {
		f, r, p := setup(t)
		if err := lock.Write(r.lockPath(1), liveProc(t)); err != nil {
			t.Fatal(err)
		}

		if err := r.pollPRFeedbackOne(context.Background(), p, *f.issues[1]); err != nil {
			t.Fatalf("pollPRFeedbackOne: %v", err)
		}

		if _, ok, _ := r.store(1).Get(prFeedbackAttemptsKey); ok {
			t.Fatal("a live run must not increment the PR-feedback counter")
		}
		if got := labelsOf(f, 1); !contains(got, "loop/plan-done") {
			t.Fatalf("a live run should leave the issue put, labels = %v", got)
		}
	})

	t.Run("parked queue alone still forwards the answers", func(t *testing.T) {
		f, r, p := setup(t)

		if err := r.pollPRFeedbackOne(context.Background(), p, *f.issues[1]); err != nil {
			t.Fatalf("pollPRFeedbackOne: %v", err)
		}

		if v, ok, _ := r.store(1).Get(prFeedbackAttemptsKey); !ok || v != "1" {
			t.Fatalf("prFeedbackAttempts = (%q, %v), want (\"1\", true)", v, ok)
		}
		if _, ok, _ := lock.Read(r.lockPath(1)); !ok {
			t.Fatal("the answer-folding re-plan should have been dispatched")
		}
		if got := labelsOf(f, 1); !contains(got, "loop/plan-in-process") {
			t.Fatalf("the resume should move the issue to in-process, labels = %v", got)
		}
		// The queue survives the resume: finishOne consumes it when the
		// re-plan completes.
		if v, ok, _ := r.store(1).Get(queuedNextLabelKey); !ok || v != "loop/code" {
			t.Fatalf("queuedNextLabelKey = (%q, %v), want (\"loop/code\", true)", v, ok)
		}
	})
}

// TestResolveMultiLoopQueuesAnswersFromQuestionsLabel is the #1490 start state:
// the issue sits on loop/plan-questions (NOT yet flipped to in-process by the
// answer comment) when loop/code arrives. Before #1492 loop/plan-questions was
// classified as a stale terminal marker and the whole answer lane was dropped;
// now the handoff is queued so the answers reach the plan first.
func TestResolveMultiLoopQueuesAnswersFromQuestionsLabel(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-questions", "loop/code")
	f.authoredComments[1] = []forges.Comment{
		{ID: 7, Author: forges.User{Login: "guettli"}, Body: "1. Which format?\n> JSON"},
	}
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{planPromptWithQuestions(), codePrompt()}
	r.stats = newTickStats()

	if err := r.resolveMultiLoop(context.Background()); err != nil {
		t.Fatalf("resolveMultiLoop: %v", err)
	}

	got := labelsOf(f, 1)
	if !contains(got, "loop/plan-questions") {
		t.Fatalf("the answer lane should stay live: %v", got)
	}
	if contains(got, "loop/code") {
		t.Fatalf("queued loop/code should be parked, not left on the issue: %v", got)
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

// TestResolveMultiLoopQuestionsLabelWithNoAnswersAdvances is the other half of
// the same decision: with nothing left to fold in (no unforwarded comment from
// an allowlisted author) there is no reason to hold the handoff back, so the
// terminal marker is auto-cleaned and the issue advances in this same tick.
// This is what keeps the ordinary plan-done → code handoff a single silent
// label swap (issue #245) instead of a queued round trip.
func TestResolveMultiLoopQuestionsLabelWithNoAnswersAdvances(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-questions", "loop/code")
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{planPromptWithQuestions(), codePrompt()}
	r.stats = newTickStats()

	if err := r.resolveMultiLoop(context.Background()); err != nil {
		t.Fatalf("resolveMultiLoop: %v", err)
	}

	got := labelsOf(f, 1)
	if !contains(got, "loop/code") || contains(got, "loop/plan-questions") {
		t.Fatalf("issue should advance straight to loop/code, labels = %v", got)
	}
	if _, ok, _ := r.store(1).Get(queuedNextLabelKey); ok {
		t.Fatal("nothing to fold in means nothing to queue")
	}
	if r.stats.autoCleaned != 1 {
		t.Errorf("autoCleaned counter = %d, want 1", r.stats.autoCleaned)
	}
}

// TestPollPRFeedbackPreservesConcurrentLabels reproduces the #1490 write race
// directly: the tick listed the issue, the human then added loop/code and
// automerge, and the resume's label move used the pre-race snapshot. The single
// SetLabels replace wiped both labels one second after they were set — silently,
// which is why the issue then stopped at loop/plan-done with nobody waiting on
// it. The move must now read the issue fresh: loop/code is parked as a queued
// handoff and the non-loop automerge label survives untouched.
func TestPollPRFeedbackPreservesConcurrentLabels(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-questions")
	f.authoredComments[1] = []forges.Comment{
		{ID: 10, Author: forges.User{Login: "guettli"}, Body: "Here are my answers."},
	}
	// The snapshot this tick is working from, taken before the human labelled.
	stale := *f.issues[1]
	f.issues[1].Labels = toLabels([]string{"loop/plan-questions", "loop/code", "automerge"})

	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	r.stats = newTickStats()
	p := planPromptWithQuestions()
	r.Repo.Prompts = []*config.Prompt{p, codePrompt()}

	if err := r.pollPRFeedbackOne(context.Background(), p, stale); err != nil {
		t.Fatalf("pollPRFeedbackOne: %v", err)
	}

	got := labelsOf(f, 1)
	if !contains(got, "loop/plan-in-process") {
		t.Fatalf("the resume should move the issue to in-process, labels = %v", got)
	}
	if !contains(got, "automerge") {
		t.Fatalf("a non-loop label added during the race must survive the move: %v", got)
	}
	if contains(got, "loop/code") {
		t.Fatalf("loop/code should be parked, not left alongside the in-process label: %v", got)
	}
	if v, ok, _ := r.store(1).Get(queuedNextLabelKey); !ok || v != "loop/code" {
		t.Fatalf("queuedNextLabelKey = (%q, %v), want (\"loop/code\", true)", v, ok)
	}
	if r.stats.labelRescued != 1 {
		t.Errorf("labelRescued counter = %d, want 1", r.stats.labelRescued)
	}
}

// TestStartOnePreservesConcurrentLabel is the same race one state earlier: the
// label lands between start()'s issue listing and the input -> in-process move.
func TestStartOnePreservesConcurrentLabel(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan")
	stale := *f.issues[1]
	f.issues[1].Labels = toLabels([]string{"loop/plan", "loop/code"})

	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	r.stats = newTickStats()
	p := planPrompt()
	r.Repo.Prompts = []*config.Prompt{p, codePrompt()}

	if err := r.startOne(context.Background(), p, stale, nil); err != nil {
		t.Fatalf("startOne: %v", err)
	}

	got := labelsOf(f, 1)
	if !contains(got, "loop/plan-in-process") || contains(got, "loop/code") {
		t.Fatalf("labels = %v, want only loop/plan-in-process", got)
	}
	if v, ok, _ := r.store(1).Get(queuedNextLabelKey); !ok || v != "loop/code" {
		t.Fatalf("queuedNextLabelKey = (%q, %v), want (\"loop/code\", true)", v, ok)
	}
}

// TestFinishOneHonoursLabelAddedDuringRun closes the last window: the label
// arrived after resolveMultiLoop had already swept this tick, so nothing parked
// it in meta, and the finishing run was about to overwrite it with its own
// terminal label. There is no run left to wait for, so the label becomes the
// transition target directly.
func TestFinishOneHonoursLabelAddedDuringRun(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	stale := *f.issues[1]
	f.issues[1].Labels = toLabels([]string{"loop/plan-in-process", "loop/code", "automerge"})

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

	if err := r.finishOne(context.Background(), planPrompt(), stale); err != nil {
		t.Fatalf("finishOne: %v", err)
	}

	got := labelsOf(f, 1)
	if !contains(got, "loop/code") {
		t.Fatalf("the label added during the run should be the target, labels = %v", got)
	}
	if contains(got, "loop/plan-done") || contains(got, "loop/plan-in-process") {
		t.Fatalf("finished run should not retain plan labels: %v", got)
	}
	if !contains(got, "automerge") {
		t.Fatalf("automerge must survive the terminal move: %v", got)
	}
	if r.stats.labelRescued != 1 {
		t.Errorf("labelRescued counter = %d, want 1", r.stats.labelRescued)
	}
	if last := f.comments[1][len(f.comments[1])-1]; !strings.Contains(last, "applying the queued transition to loop/code") {
		t.Errorf("expected an applied-transition note, got %q", last)
	}
}

// TestCIPassAppliesQueuedTransition: a CI-gated prompt's terminal transition is
// the last point at which a handoff parked while the gate was waiting can still
// be honoured — the cleanup that follows it clears the queue key. Without this
// the user would get a "queued transition" note and then silence.
func TestCIPassAppliesQueuedTransition(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-ci-pending")
	f.prsByPrefix["issue-1-"] = &tracker.PR{Number: 7, Head: "issue-1-foo", HeadSHA: "abc123", HTMLURL: "u"}
	f.ciStatus["abc123"] = tracker.CIStatusSuccess

	r := newRunner(t, f, "")
	p := codeWithCIGatePrompt()
	r.Repo.Prompts = []*config.Prompt{p, reviewPrompt()}
	r.stats = newTickStats()
	if err := r.store(1).Set(queuedNextLabelKey, "loop/review"); err != nil {
		t.Fatal(err)
	}

	if err := r.pollCIGates(context.Background(), p); err != nil {
		t.Fatalf("pollCIGates: %v", err)
	}

	got := labelsOf(f, 1)
	if !contains(got, "loop/review") {
		t.Fatalf("queued handoff should be honoured at CI pass, labels = %v", got)
	}
	if contains(got, "loop/code-done") || contains(got, "loop/code-ci-pending") {
		t.Fatalf("labels = %v, want only loop/review", got)
	}
	if _, ok, _ := r.store(1).Get(queuedNextLabelKey); ok {
		t.Fatal("queuedNextLabelKey should be cleared once applied")
	}
}

// TestFinishOneNotesLabelThatLostTheRace: the first competing InputLabel becomes
// the finishing run's target, the second cannot be queued behind it (cleanup
// clears the queue key on a terminal transition), so it is named in a comment
// rather than vanishing.
func TestFinishOneNotesLabelThatLostTheRace(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	stale := *f.issues[1]
	f.issues[1].Labels = toLabels([]string{"loop/plan-in-process", "loop/code", "loop/review"})

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{planPrompt(), codePrompt(), reviewPrompt()}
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

	if err := r.finishOne(context.Background(), planPrompt(), stale); err != nil {
		t.Fatalf("finishOne: %v", err)
	}

	got := labelsOf(f, 1)
	if !contains(got, "loop/code") || len(loopLabels(*f.issues[1])) != 1 {
		t.Fatalf("labels = %v, want only loop/code", got)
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

// TestMoveLoopLabelNotesNonQueueableDrop: a dropped loop/* label that is nobody's
// InputLabel cannot be queued, so the move proceeds and the drop is named in a
// comment. A silent drop is what made #1490 look finished.
func TestMoveLoopLabelNotesNonQueueableDrop(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process", "loop/code-done")
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{planPrompt(), codePrompt()}
	r.stats = newTickStats()

	if err := r.moveLoopLabel(context.Background(), planPrompt(), *f.issues[1], "loop/plan-done"); err != nil {
		t.Fatalf("moveLoopLabel: %v", err)
	}

	got := labelsOf(f, 1)
	if !contains(got, "loop/plan-done") || len(loopLabels(*f.issues[1])) != 1 {
		t.Fatalf("labels = %v, want only loop/plan-done", got)
	}
	if len(f.comments[1]) != 1 || !strings.Contains(f.comments[1][0], "dropped label loop/code-done") {
		t.Fatalf("expected a comment naming the dropped label, got %v", f.comments[1])
	}
	if r.stats.labelDropNoted != 1 {
		t.Errorf("labelDropNoted counter = %d, want 1", r.stats.labelDropNoted)
	}
	if _, ok, _ := r.store(1).Get(queuedNextLabelKey); ok {
		t.Fatal("a non-InputLabel must not be queued")
	}
}

// TestMoveLoopLabelFirstQueuedLabelWins: only one handoff can be parked per
// issue. The second competing InputLabel is reported as ignored rather than
// overwriting the first, so the outcome does not depend on which write landed
// last.
func TestMoveLoopLabelFirstQueuedLabelWins(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process", "loop/review")
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{planPrompt(), codePrompt(), reviewPrompt()}
	r.stats = newTickStats()
	if err := r.store(1).Set(queuedNextLabelKey, "loop/code"); err != nil {
		t.Fatal(err)
	}

	if err := r.moveLoopLabel(context.Background(), planPrompt(), *f.issues[1], "loop/plan-done"); err != nil {
		t.Fatalf("moveLoopLabel: %v", err)
	}

	if v, ok, _ := r.store(1).Get(queuedNextLabelKey); !ok || v != "loop/code" {
		t.Fatalf("queuedNextLabelKey = (%q, %v), want the first queue (\"loop/code\", true)", v, ok)
	}
	if len(f.comments[1]) != 1 || !strings.Contains(f.comments[1][0], "loop/review was ignored") {
		t.Fatalf("expected an ignored-label note, got %v", f.comments[1])
	}
}

// TestSweepQueuedTransitionsAppliesStuckQueue is the deadlock guard that makes
// "queue the handoff" safe: an issue parked on a terminal label with a queued
// InputLabel and no run in flight has nobody left to fire the transition (the
// answers were already forwarded, or the feedback budget / cost cap means no
// resume will happen), so the sweep applies it.
func TestSweepQueuedTransitionsAppliesStuckQueue(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-questions")
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{planPromptWithQuestions(), codePrompt()}
	r.stats = newTickStats()
	if err := r.store(1).Set(queuedNextLabelKey, "loop/code"); err != nil {
		t.Fatal(err)
	}

	if err := r.sweepQueuedTransitions(context.Background()); err != nil {
		t.Fatalf("sweepQueuedTransitions: %v", err)
	}

	got := labelsOf(f, 1)
	if !contains(got, "loop/code") || contains(got, "loop/plan-questions") {
		t.Fatalf("stuck queue should be applied, labels = %v", got)
	}
	if _, ok, _ := r.store(1).Get(queuedNextLabelKey); ok {
		t.Fatal("queuedNextLabelKey should be cleared once applied")
	}
	if r.stats.labelRescued != 1 {
		t.Errorf("labelRescued counter = %d, want 1", r.stats.labelRescued)
	}
}

// TestSweepQueuedTransitionsWaitsForLiveRun: the same sweep must not pre-empt
// the answer-folding run a handoff parked earlier in this very tick is waiting
// for. A live lock means finishOne will consume the queue itself.
func TestSweepQueuedTransitionsWaitsForLiveRun(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{planPromptWithQuestions(), codePrompt()}
	r.stats = newTickStats()
	if err := r.store(1).Set(queuedNextLabelKey, "loop/code"); err != nil {
		t.Fatal(err)
	}
	if err := lock.Write(r.lockPath(1), liveProc(t)); err != nil {
		t.Fatal(err)
	}

	if err := r.sweepQueuedTransitions(context.Background()); err != nil {
		t.Fatalf("sweepQueuedTransitions: %v", err)
	}

	if v, ok, _ := r.store(1).Get(queuedNextLabelKey); !ok || v != "loop/code" {
		t.Fatalf("queuedNextLabelKey = (%q, %v), want (\"loop/code\", true)", v, ok)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/plan-in-process") {
		t.Fatalf("a live run should be left alone, labels = %v", got)
	}
}

// TestMoveLoopLabelFallsBackOnLiveReadFailure: a forge hiccup on the pre-move
// read must not block a transition the agent already earned. The move happens
// from the caller's snapshot and the lost race protection is counted.
func TestMoveLoopLabelFallsBackOnLiveReadFailure(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan")
	f.getIssueLiveErr = errors.New("forge boom")
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{planPrompt(), codePrompt()}
	r.stats = newTickStats()

	if err := r.moveLoopLabel(context.Background(), planPrompt(), *f.issues[1], "loop/plan-in-process"); err != nil {
		t.Fatalf("moveLoopLabel: %v", err)
	}

	if got := labelsOf(f, 1); !contains(got, "loop/plan-in-process") {
		t.Fatalf("the move must still happen, labels = %v", got)
	}
	if r.stats.staleLabelMove != 1 {
		t.Errorf("staleLabelMove counter = %d, want 1", r.stats.staleLabelMove)
	}
}

// TestAnswerAndAdvanceReachesCodeLane walks the documented "post your answers,
// then add loop/code" flow to its end state for each ordering the docs promise,
// from both of the plan prompt's terminal states. The mechanism differs per row
// — queue the handoff and fold the answers in with one re-plan, or advance
// straight away because there is nothing left to fold — but the outcome must
// not: the issue ends up in the code lane. On #1490 it stopped at
// loop/plan-done and sat there for hours (issue #1492).
func TestAnswerAndAdvanceReachesCodeLane(t *testing.T) {
	// completeRun finishes the acpx run the loop just dispatched: write a
	// success result where finishOne will look for it and expire the lock.
	completeRun := func(t *testing.T, r *Runner, n int) {
		t.Helper()
		dir, ok, err := r.store(n).LatestRunDir()
		if err != nil || !ok {
			t.Fatalf("latest run dir = (%v, %v)", ok, err)
		}
		if err := os.WriteFile(filepath.Join(dir, agent.OutputFile), []byte(successOutput("Plan updated.")), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := lock.Write(r.lockPath(n), lock.Info{PID: 4000000, Match: "node"}); err != nil {
			t.Fatal(err)
		}
	}

	for _, tc := range []struct {
		name string
		// start is the loop/* label the issue carries when loop/code arrives.
		start string
		// answered is true when the answer comment has not been forwarded yet,
		// so one answer-folding re-plan is still owed (the label arrived before
		// or during it); false models the label arriving after the re-plan.
		answered bool
	}{
		{name: "plan-questions, label before the re-plan", start: "loop/plan-questions", answered: true},
		{name: "plan-questions, label after the re-plan", start: "loop/plan-questions"},
		{name: "plan-done, label before the re-plan", start: "loop/plan-done", answered: true},
		{name: "plan-done, label after the re-plan", start: "loop/plan-done"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake()
			f.add(1, "guettli", "open", tc.start, "loop/code", "automerge")
			if tc.answered {
				f.authoredComments[1] = []forges.Comment{
					{ID: 11, Author: forges.User{Login: "guettli"}, Body: "Here are my answers."},
				}
			}
			r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
			p := planPromptWithQuestions()
			r.Repo.Prompts = []*config.Prompt{p, codePrompt()}

			if err := r.Run(context.Background()); err != nil {
				t.Fatalf("Run: %v", err)
			}
			if tc.answered {
				if got := labelsOf(f, 1); !contains(got, "loop/plan-in-process") {
					t.Fatalf("the answers should drive one re-plan before the handoff, labels = %v", got)
				}
				completeRun(t, r, 1)
				if err := r.Run(context.Background()); err != nil {
					t.Fatalf("Run (finish): %v", err)
				}
			}

			got := labelsOf(f, 1)
			// Either label is the right answer: the issue reached the code
			// prompt's lane, and start() may already have picked it up in the
			// same tick.
			if !contains(got, "loop/code") && !contains(got, "loop/code-in-process") {
				t.Fatalf("flow did not reach the code lane, labels = %v", got)
			}
			if contains(got, SupervisorLabel) {
				t.Fatalf("the documented flow must not escalate: %v", got)
			}
			if len(loopLabels(*f.issues[1])) != 1 {
				t.Fatalf("exactly one loop/* label expected, got %v", got)
			}
			if !contains(got, "automerge") {
				t.Fatalf("a non-loop label must survive every transition: %v", got)
			}
		})
	}
}
