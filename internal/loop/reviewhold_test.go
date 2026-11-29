package loop

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/lock"
	"github.com/guettli/agentloop/internal/tracker"
)

// stageReviewStartFailure sets up a stale lock plus a finished review run whose
// output.json is the staging-failure record agent.Run writes when `acpx sessions
// ensure` exits non-zero — the exact shape issue #1411 was reported as.
func stageReviewStartFailure(t *testing.T, r *Runner, n int, detail string) {
	t.Helper()
	if err := lock.Write(r.lockPath(n), lock.Info{PID: 4000000, Match: "node"}); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(n).CreateRun(now())
	if err != nil {
		t.Fatal(err)
	}
	cause := fmt.Errorf("agent %q: ensureSession failed: acpx sessions ensure %q: exit status 1: %s",
		"gemini", fmt.Sprintf("agentloop-r-issue-%d-review", n), detail)
	if err := agent.WritePreflightFailure(runDir, agent.EnsureSessionErrorKind, cause); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(r.cloneDir(n), 0o755); err != nil {
		t.Fatal(err)
	}
}

// reviewHoldRunner is reviewRunner with the review prompt routed to a gemini
// tool, so reviewAgentOf resolves to something other than claude.
func reviewHoldRunner(t *testing.T, f *fakeTracker) *Runner {
	t.Helper()
	r := reviewRunner(t, f)
	r.Acpx = &agent.Config{
		Agent:      "claude",
		GlobalArgs: []string{"--approve-all"},
		Tools: []agent.ToolConfig{
			{Name: "gemini", Label: "ai/gemini", Agent: "gemini", GlobalArgs: []string{"--approve-all"}},
		},
	}
	for _, p := range r.Repo.Prompts {
		if p.ReviewsPR {
			p.Tool = "gemini"
			p.MaxInfraRetries = 2
		}
	}
	return r
}

// The core of issue #1411: a reviewing agent that cannot start must NOT escalate
// the issue. It retries on the infra budget, and only then parks the lane — with
// the issue still sitting at loop/review, marked, un-escalated, and with the real
// cause (not "Internal error") in a single comment.
func TestReviewerStartFailureRetriesThenParksTheLane(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/review-in-process")
	r := reviewHoldRunner(t, f)
	n := &recordedNotifier{}
	r.Notifier = n

	const detail = "ENOENT: no such file or directory, mkdir '/home/agent/.gemini/tmp'"

	// Attempts 1..MaxInfraRetries: back to loop/review, no marker, no escalation.
	for attempt := 1; attempt <= 2; attempt++ {
		stageReviewStartFailure(t, r, 1, detail)
		if err := r.Run(context.Background()); err != nil {
			t.Fatalf("attempt %d: Run: %v", attempt, err)
		}
		got := labelsOf(f, 1)
		if !contains(got, "loop/review") {
			t.Fatalf("attempt %d: issue left loop/review: %v", attempt, got)
		}
		if contains(got, SupervisorLabel) {
			t.Fatalf("attempt %d: a reviewer that cannot start must not escalate the issue: %v", attempt, got)
		}
		if _, active, err := r.activeReviewerHold(); err != nil || active {
			t.Fatalf("attempt %d: the lane parked before the retry budget was spent (active=%v err=%v)",
				attempt, active, err)
		}
		if len(f.comments[1]) != 0 {
			t.Fatalf("attempt %d: a retried start failure must stay silent, got %v", attempt, f.comments[1])
		}
		// The retry sets an infra backoff gate; clear it so the next staged
		// failure is dispatched in this test rather than waiting out the delay.
		if err := r.store(1).Delete(infraNextAttemptKey); err != nil {
			t.Fatal(err)
		}
		if err := f.SetLabels(context.Background(), 1, []string{"loop/review-in-process"}); err != nil {
			t.Fatal(err)
		}
	}

	// The budget is spent: the lane parks.
	stageReviewStartFailure(t, r, 1, detail)
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	got := labelsOf(f, 1)
	if !contains(got, "loop/review") {
		t.Errorf("the parked issue must wait at loop/review, got %v", got)
	}
	if contains(got, SupervisorLabel) {
		t.Errorf("the park must not escalate: %v", got)
	}
	if !contains(got, ReviewBlockedLabel) {
		t.Errorf("the parked issue must carry %q so a reader can see why: %v", ReviewBlockedLabel, got)
	}
	h, active, err := r.activeReviewerHold()
	if err != nil || !active {
		t.Fatalf("the lane did not park (active=%v err=%v)", active, err)
	}
	if h.Agent != "gemini" {
		t.Errorf("hold agent = %q, want gemini — the park must name the agent that failed", h.Agent)
	}
	if !strings.Contains(h.Detail, "ENOENT") {
		t.Errorf("hold detail = %q, want the agent's real cause", h.Detail)
	}
	if len(f.comments[1]) != 1 {
		t.Fatalf("want exactly one park comment, got %v", f.comments[1])
	}
	if !strings.Contains(f.comments[1][0], "ENOENT") {
		t.Errorf("the park comment does not carry the real cause: %q", f.comments[1][0])
	}
	if calls := n.snapshot(); len(calls) != 1 {
		t.Fatalf("want exactly one notification, got %d: %v", len(calls), calls)
	} else if !strings.Contains(calls[0].title, "review agent cannot start") {
		t.Errorf("notification title = %q", calls[0].title)
	}
}

// Issue 2..N must never dispatch while the lane is parked: they get the marker
// and nothing else. This is the whole point — before #1411 each of them burned
// its own run and its own NeedSupervisor escalation.
func TestParkedReviewLaneQueuesFurtherIssuesSilently(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/review-in-process")
	f.add(2, "guettli", "open", "loop/review")
	r := reviewHoldRunner(t, f)
	for _, p := range r.Repo.Prompts {
		if p.ReviewsPR {
			p.MaxInfraRetries = 0 // park on the first failure
		}
	}
	notif := &recordedNotifier{}
	r.Notifier = notif
	f.prsByPrefix["issue-2-"] = f.prsByPrefix["issue-1-"]

	stageReviewStartFailure(t, r, 1, "Internal error: details=boom")
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if _, active, _ := r.activeReviewerHold(); !active {
		t.Fatal("the lane did not park")
	}
	commentsAfterPark := len(f.comments[2])

	// Two more ticks in the same episode.
	for i := range 2 {
		if err := r.Run(context.Background()); err != nil {
			t.Fatalf("tick %d: Run: %v", i, err)
		}
	}
	got := labelsOf(f, 2)
	if !contains(got, "loop/review") {
		t.Errorf("issue 2 must stay queued at loop/review, got %v", got)
	}
	if contains(got, "loop/review-in-process") {
		t.Errorf("issue 2 was dispatched into a reviewer known to be broken: %v", got)
	}
	if contains(got, SupervisorLabel) {
		t.Errorf("issue 2 must not escalate: %v", got)
	}
	if !contains(got, ReviewBlockedLabel) {
		t.Errorf("issue 2 must carry %q so the queue is visible: %v", ReviewBlockedLabel, got)
	}
	if len(f.comments[2]) != commentsAfterPark {
		t.Errorf("a queued issue must not be commented on, got %v", f.comments[2])
	}
	if calls := notif.snapshot(); len(calls) != 1 {
		t.Errorf("one episode must notify exactly once across ticks, got %d", len(calls))
	}
}

// A successful review run releases the lane: the marker comes off every issue
// carrying it, not only the one that ran.
func TestSuccessfulReviewReleasesTheLane(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/review-in-process")
	f.add(2, "guettli", "open", "loop/review", ReviewBlockedLabel)
	r := reviewHoldRunner(t, f)
	if err := r.writeReviewerHold(reviewerHoldFile{
		Until:     now().Add(reviewerHoldBackstop),
		Prompt:    "review",
		Agent:     "gemini",
		Detail:    "Internal error",
		Signature: "deadbeef",
		ArmedAt:   now(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := r.store(2).Set(reviewerHoldNotifiedKey, "deadbeef"); err != nil {
		t.Fatal(err)
	}

	finishReviewWith(t, f, r, "Looks good.\\n\\n<!-- loop-route: approve -->")

	if _, active, err := r.activeReviewerHold(); err != nil || active {
		t.Fatalf("a successful review must release the lane (active=%v err=%v)", active, err)
	}
	if got := labelsOf(f, 2); contains(got, ReviewBlockedLabel) {
		t.Errorf("issue 2 kept the marker after the reviewer recovered: %v", got)
	}
	if v, ok, _ := r.store(2).Get(reviewerHoldNotifiedKey); ok && v != "" {
		t.Errorf("the per-issue episode key survived the release (%q); a future park would stay silent", v)
	}
}

// The park is for reviewers that never START. A review that ran, produced output
// and then failed is this review's problem, so it keeps the existing per-issue
// handling — sweeping it into the park would hide a real defect behind a
// fleet-level "the reviewer is down".
func TestMidReviewFailureIsNotAPark(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/review-in-process")
	r := reviewHoldRunner(t, f)

	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "node"}); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(1).CreateRun(now())
	if err != nil {
		t.Fatal(err)
	}
	// Stream output, then a terminal error: the agent clearly started.
	out := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"reading the diff"}}}}
{"jsonrpc":"2.0","id":"1","error":{"code":-32000,"message":"the model refused to continue"}}
`
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(r.cloneDir(1), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if _, active, _ := r.activeReviewerHold(); active {
		t.Error("a mid-review failure parked the whole lane")
	}
	if got := labelsOf(f, 1); contains(got, ReviewBlockedLabel) {
		t.Errorf("a mid-review failure must not be marked as a reviewer outage: %v", got)
	}
}

// The same staged failure on a prompt that is NOT a review must not arm the
// review-lane park: the park is scoped to the review lane on purpose, because
// the coding lane's failure is not something another issue can queue behind.
//
// This test also asserted an immediate escalation. That was the behaviour of the
// day rather than the property being protected, and it was the wrong behaviour: a
// start failure means the agent was never prompted, so there is no session for
// maybeRestart to resume and the restart budget's same-signature branch escalated
// on the second occurrence — which parked seven sharedinbox issues on
// NeedSupervisor for a `sessions ensure` that was merely slow. The class now
// rides MaxInfraRetries like every other "the worker never reached the agent"
// failure (#1366) and escalates once that budget is spent; see
// TestRunSessionSetupFailureRidesInfraBudget and
// TestRunSessionSetupFailureEscalatesWhenInfraBudgetSpent for both halves.
func TestNonReviewPromptStartFailureDoesNotParkTheReviewLane(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, stub(t, "true"))

	stageReviewStartFailure(t, r, 1, "Internal error")
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if _, active, _ := r.activeReviewerHold(); active {
		t.Error("a non-review prompt armed the review-lane park")
	}
	if got := labelsOf(f, 1); contains(got, ReviewBlockedLabel) {
		t.Errorf("a non-review prompt must not be marked as a reviewer outage: %v", got)
	}
	if got := labelsOf(f, 1); contains(got, SupervisorLabel) {
		t.Errorf("the first start failure must not escalate while the infra budget is intact: %v", got)
	}
}

// A non-claude reviewer's 401 must not arm the fleet-wide Claude auth hold.
// handleAuthHold's episode key is $HOME/.claude/.credentials.json's fingerprint
// and its release condition is that file reporting a valid token, so a gemini
// auth failure reaching it would park ALL dispatch on a credential that is fine
// — and never release, because nothing about the claude credential will change.
func TestGeminiAuthFailureOnReviewDoesNotParkTheFleet(t *testing.T) {
	origHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", origHome) }()
	_ = os.Setenv("HOME", t.TempDir())

	f := newFake()
	f.add(1, "guettli", "open", "loop/review-in-process")
	r := reviewHoldRunner(t, f)

	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "node"}); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(1).CreateRun(now())
	if err != nil {
		t.Fatal(err)
	}
	out := `{"jsonrpc":"2.0","id":"1","error":{"code":-32603,"message":"Internal error: Failed to authenticate. API Error: 401 Invalid authentication credentials"}}` + "\n"
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(r.cloneDir(1), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	cd, err := r.readCooldown()
	if err != nil {
		t.Fatalf("readCooldown: %v", err)
	}
	if cd.Reason == cooldownReasonAuth {
		t.Errorf("a gemini 401 armed the Claude auth hold and stopped the whole fleet: %+v", cd)
	}
	// It took the reviewer-start path instead: bounded retry, back at loop/review.
	count, err := readCounter(r.store(1), reviewStartRetriesKey)
	if err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Errorf("review-start retries = %d, want 1 — the failure did not route to the review lane", count)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/review") || contains(got, SupervisorLabel) {
		t.Errorf("labels = %v, want the issue waiting at loop/review un-escalated", got)
	}
}

// The episode key must not depend on which issue hit the fault. The backstop
// deliberately elapses and the re-probe is usually a DIFFERENT issue, so a
// per-issue signature would make every re-arm look like a new event and notify
// every 30 minutes forever — the #799 failure mode this is built to avoid.
func TestReviewerHoldEpisodeIgnoresPerIssueTokens(t *testing.T) {
	a := reviewerHoldEpisode(`agent "gemini": ensureSession failed: acpx sessions ensure ` +
		`"agentloop-r-issue-1398-review": exit status 1: Internal error: boom`)
	b := reviewerHoldEpisode(`agent "gemini": ensureSession failed: acpx sessions ensure ` +
		`"agentloop-r-issue-606-review": exit status 1: Internal error: boom`)
	if a == "" {
		t.Fatal("episode signature is empty")
	}
	if a != b {
		t.Errorf("two issues failing identically got different episodes (%s vs %s)", a, b)
	}
	c := reviewerHoldEpisode(`agent "gemini": ensureSession failed: acpx sessions ensure ` +
		`"agentloop-r-issue-1398-review": exit status 1: Authentication required`)
	if a == c {
		t.Error("a genuinely different cause must start a new episode")
	}
}

// The review gate used to be purely positional: pollAutoMerge scans the coding
// prompt's OutputLabel and, with a review wired, only the reviewer's approve
// route puts an issue there. Issue #1411 made "unreviewed" an ordinary state, so
// the invariant is checked. An issue sitting at loop/code-done with no recorded
// approval must not be merged — it is flagged for a human instead.
func TestAutoMergeRefusesAPRWithNoRecordedReview(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done", "automerge")
	seedReadyPR(f, "7", "abc123", tracker.CIStatusSuccess, tracker.MergeableYes, "automerge")
	r := reviewRunner(t, f)

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(f.merged) != 0 {
		t.Fatalf("auto-merge merged a pull request no reviewer approved: %+v", f.merged)
	}
	if got := labelsOf(f, 1); contains(got, SupervisorLabel) {
		t.Errorf("the gate must flag for a human, not escalate: %v", got)
	}
}

// And the other half: a recorded approval merges exactly as before. Without
// this, the gate above would be indistinguishable from "auto-merge is broken".
func TestAutoMergeProceedsWithARecordedReview(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done", "automerge")
	seedReadyPR(f, "7", "abc123", tracker.CIStatusSuccess, tracker.MergeableYes, "automerge")
	r := reviewRunner(t, f)
	if err := r.store(1).Set(reviewApprovedKey, "review@2026-10-02T00:00:00Z pr=7 sha=abc123"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(f.merged) != 1 || f.merged[0].Number != 7 {
		t.Fatalf("an approved PR was not merged: %+v", f.merged)
	}
}

// A repo with no review prompt at all must be completely unaffected and keep
// merging on the CI gate alone. (Production always loads the built-in review;
// see TestAutoMergeGateIsInertWhenNothingFeedsTheReviewPrompt for that shape.)
func TestAutoMergeGateIsInertWithoutAReviewPrompt(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done", "automerge")
	seedReadyPR(f, "7", "abc123", tracker.CIStatusSuccess, tracker.MergeableYes, "automerge")
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithAutoMergePrompt()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(f.merged) != 1 {
		t.Fatalf("a repo without a review step must still auto-merge: %+v", f.merged)
	}
}

// The built-in review prompt is merged into every repo, so "no review step"
// in production means a review prompt that nothing feeds, not an absent one.
// Its approve route alone must not wire the gate, or every repo that never
// opted in parks its automerge PRs forever (guettli/konmon issues #80-#82,
// PRs #84-#86).
func TestAutoMergeGateIsInertWhenNothingFeedsTheReviewPrompt(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done", "automerge")
	seedReadyPR(f, "7", "abc123", tracker.CIStatusSuccess, tracker.MergeableYes, "automerge")
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithAutoMergePrompt(), prReviewPrompt()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(f.merged) != 1 {
		t.Fatalf("a repo whose review prompt is not wired in must still auto-merge: %+v", f.merged)
	}
}

// A review that approves writes the marker down, so the approval survives
// clearReviewState and the gate above lets the next tick merge. The two halves
// have to agree or the review step would gate itself out.
func TestReviewApprovalIsRecordedForTheMergeGate(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/review-in-process")
	r := reviewRunner(t, f)
	// What the dispatch recorded as the PR and head handed to the reviewer.
	if err := r.store(1).Set(reviewTargetKey, "pr=7 sha=abc123"); err != nil {
		t.Fatal(err)
	}

	finishReviewWith(t, f, r, "Looks good.\\n\\n<!-- loop-route: approve -->")

	got, ok, err := r.store(1).Get(reviewApprovedKey)
	if err != nil {
		t.Fatal(err)
	}
	if !ok || got == "" {
		t.Fatal("an approved review recorded nothing; auto-merge would hold the PR forever")
	}
	if !strings.HasPrefix(got, "review@") {
		t.Errorf("approval marker = %q, want it to name the approving prompt", got)
	}
	if pr, sha, bound := parseReviewApproval(got); !bound || pr != 7 || sha != "abc123" {
		t.Errorf("approval marker = %q, want it bound to PR #7 at abc123 (#1596)", got)
	}
	if _, ok, _ := r.store(1).Get(reviewTargetKey); ok {
		t.Error("the dispatch-time review target should be cleared once the approval holds it")
	}
}
