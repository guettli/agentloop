package loop

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	forges "github.com/git-pkgs/forge"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/lock"
	"github.com/guettli/agentloop/internal/tracker"
)

// codeGatedToReviewPrompt is the code prompt wired to hand a CI-green PR to
// the review step instead of straight to its own terminal state.
func codeGatedToReviewPrompt() *config.Prompt {
	return &config.Prompt{
		Name:                  "code",
		InputLabel:            "loop/code",
		InProcessLabel:        "loop/code-in-process",
		OutputLabel:           "loop/code-done",
		CIGateLabel:           "loop/code-ci-pending",
		CIPassLabel:           "loop/review",
		AutoMergeLabel:        config.DefaultAutoMergeLabel,
		WaitingForReviewLabel: config.DefaultWaitingForReviewLabel,
		MaxCIFixes:            config.DefaultMaxCIFixes,
		MaxPRFeedback:         config.DefaultMaxPRFeedback,
		MergeMethod:           config.DefaultMergeMethod,
		MaxConflictFixes:      config.DefaultMaxConflictFixes,
		MergeFixConcurrency:   config.DefaultMergeFixConcurrency,
		OpenOnly:              true,
		Concurrency:           1,
		Timeout:               config.DefaultTimeout,
		MaxRestarts:           config.DefaultMaxRestarts,
		Body:                  "write the code",
	}
}

func prReviewPrompt() *config.Prompt {
	return &config.Prompt{
		Name:            "review",
		InputLabel:      "loop/review",
		InProcessLabel:  "loop/review-in-process",
		OutputLabel:     "loop/review-done",
		ReviewsPR:       true,
		MaxPRFeedback:   0,
		MaxReviewCycles: config.DefaultMaxReviewCycles,
		OpenOnly:        true,
		Concurrency:     1,
		Timeout:         config.DefaultTimeout,
		MaxRestarts:     config.DefaultMaxRestarts,
		Routes: map[string]string{
			"approve":           "loop/code-done",
			"changes-requested": "loop/code",
			"blocked":           SupervisorLabel,
		},
		Body: "review the PR",
	}
}

// reviewRunner returns a runner with the code+review pair wired up and an
// open PR on the issue's branch.
func reviewRunner(t *testing.T, f *fakeTracker) *Runner {
	t.Helper()
	// A real stub binary: a CI pass may hand the issue to the review step and
	// start it inside the same tick (prompts run in alphabetical order, and
	// "code" sorts before "review").
	r := newRunner(t, f, stub(t, "sleep 0.1\ntrue"))
	r.Repo.Prompts = []*config.Prompt{codeGatedToReviewPrompt(), prReviewPrompt()}
	f.prsByPrefix["issue-1-"] = &tracker.PR{
		Number: 7, Head: "issue-1-foo", Base: "main", HeadSHA: "abc123",
		HTMLURL: "https://forge.example/pr/7",
	}
	return r
}

// finishReviewWith drives one tick over an in-process review run whose final
// message is text, and returns the fake for assertions.
func finishReviewWith(t *testing.T, f *fakeTracker, r *Runner, text string) {
	t.Helper()
	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "node"}); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(1).CreateRun(now())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(successOutput(text)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
}

// A CI pass on a repo wired for review parks the issue at loop/review (or
// starts the review in the same tick) rather than reaching the code prompt's
// terminal state, which is what gates auto-merge: pollAutoMerge only scans
// loop/code-done, so the merge cannot happen before the review has run.
func TestCIPassRoutesToReview(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-ci-pending")
	r := reviewRunner(t, f)
	f.ciStatus["abc123"] = tracker.CIStatusSuccess

	if err := os.MkdirAll(r.cloneDir(1), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	got := labelsOf(f, 1)
	if contains(got, "loop/code-done") {
		t.Fatalf("CI pass must not reach the code terminal state before the review: %v", got)
	}
	if !contains(got, "loop/review") && !contains(got, "loop/review-in-process") {
		t.Fatalf("CI pass should hand the issue to the review step: %v", got)
	}
}

// The reviewer's verdict is posted on the PR, not the issue: a review belongs
// where a reviewer looks for it.
func TestReviewResultPostedOnThePR(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/review-in-process")
	r := reviewRunner(t, f)
	if err := r.store(1).Set(codePRNumberKey, "7"); err != nil {
		t.Fatal(err)
	}

	finishReviewWith(t, f, r, "Looks correct.\\n\\n<!-- loop-route: approve -->")

	if len(f.comments[7]) == 0 || !strings.Contains(f.comments[7][0], "Looks correct.") {
		t.Fatalf("the review must be commented on PR 7; PR comments=%v issue comments=%v",
			f.comments[7], f.comments[1])
	}
	for _, c := range f.comments[1] {
		if strings.Contains(c, "Looks correct.") {
			t.Fatal("the review must not also be posted on the issue")
		}
	}
}

// An approving review advances the issue to the code prompt's terminal state,
// where auto-merge and the Web UI's guidance card already live.
func TestReviewApproveAdvancesToCodeDone(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/review-in-process")
	r := reviewRunner(t, f)
	if err := r.store(1).Set(codePRNumberKey, "7"); err != nil {
		t.Fatal(err)
	}

	finishReviewWith(t, f, r, "Ship it.\\n\\n<!-- loop-route: approve -->")

	if got := labelsOf(f, 1); !contains(got, "loop/code-done") {
		t.Fatalf("approve should advance to the code prompt's output label: %v", got)
	}
}

// The review the loop posts on the PR must not come back on the next tick as
// "new maintainer feedback" and relaunch the coding agent. The comment is
// written by the loop's own allowlisted account, so what keeps it out is the
// agentloop: prefix that filterNewFeedbackComments skips.
func TestReviewCommentIsFilteredFromPRFeedback(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/review-in-process")
	r := reviewRunner(t, f)
	if err := r.store(1).Set(codePRNumberKey, "7"); err != nil {
		t.Fatal(err)
	}

	finishReviewWith(t, f, r, "Ship it.\\n\\n<!-- loop-route: approve -->")

	if len(f.comments[7]) == 0 {
		t.Fatal("the review must be posted on the PR")
	}
	posted := f.comments[7][0]
	if !strings.Contains(posted, "Ship it.") {
		t.Fatalf("the review text must survive: %q", posted)
	}
	// The exact property pollPRFeedback relies on.
	kept, _ := filterNewFeedbackComments(
		[]forges.Comment{{ID: 1, Author: forges.User{Login: "guettli"}, Body: posted}},
		0, r.loginAllowed)
	if len(kept) != 0 {
		t.Fatalf("the loop's own review must not be forwarded back as feedback: %q", posted)
	}
}

// A PR comment is written through CreatePRComment, not CreateComment: the two
// invalidate different mirror buckets, and using the issue one with a PR
// number re-parents the PR's mirrored comments and leaves ListPRComments
// empty.
func TestReviewUsesPRCommentWrite(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/review-in-process")
	r := reviewRunner(t, f)
	if err := r.store(1).Set(codePRNumberKey, "7"); err != nil {
		t.Fatal(err)
	}

	finishReviewWith(t, f, r, "Ship it.\\n\\n<!-- loop-route: approve -->")

	if f.prCommentCalls == 0 {
		t.Error("the review must be posted with CreatePRComment")
	}
}

// changes-requested hands the issue back to the coding prompt and stashes the
// findings for its next run.
func TestReviewChangesRequestedReQueuesCode(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/review-in-process")
	r := reviewRunner(t, f)
	if err := r.store(1).Set(codePRNumberKey, "7"); err != nil {
		t.Fatal(err)
	}

	finishReviewWith(t, f, r, "1. foo.go:10 leaks a file handle.\\n\\n<!-- loop-route: changes-requested -->")

	got := labelsOf(f, 1)
	if !contains(got, "loop/code") && !contains(got, "loop/code-in-process") {
		t.Fatalf("changes-requested should hand back to the coding prompt: %v", got)
	}
	findings, ok, err := r.store(1).Get(reviewFindingsKey)
	if err != nil {
		t.Fatal(err)
	}
	if !ok || !strings.Contains(findings, "leaks a file handle") {
		t.Fatalf("the findings must be stashed for the coding run, got %q (ok=%v)", findings, ok)
	}
	if n, _ := readCounter(r.store(1), reviewCyclesKey); n != 1 {
		t.Fatalf("review cycle counter = %d, want 1", n)
	}
}

// Once the cycle budget is spent the issue goes to a human instead of
// starting another code + CI + review lap.
func TestReviewCycleBudgetEscalates(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/review-in-process")
	r := reviewRunner(t, f)
	if err := r.store(1).Set(codePRNumberKey, "7"); err != nil {
		t.Fatal(err)
	}
	if err := r.store(1).Set(reviewCyclesKey, strconv.Itoa(config.DefaultMaxReviewCycles)); err != nil {
		t.Fatal(err)
	}

	finishReviewWith(t, f, r, "Still wrong.\\n\\n<!-- loop-route: changes-requested -->")

	if got := labelsOf(f, 1); !contains(got, SupervisorLabel) {
		t.Fatalf("an exhausted review budget must escalate: %v", got)
	}
	// The escalation resets the round so clearing NeedSupervisor does not
	// re-escalate on the very next review.
	if _, ok, _ := r.store(1).Get(reviewCyclesKey); ok {
		t.Fatal("escalation must clear the review cycle counter")
	}
}

// A review prompt with no PR to review must fail loudly rather than run
// against the base branch and report that it found nothing wrong.
func TestReviewWithoutPRescalates(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/review")
	r := newRunner(t, f, stub(t, "sleep 0.1\ntrue"))
	r.Repo.Prompts = []*config.Prompt{codeGatedToReviewPrompt(), prReviewPrompt()}
	// No PR registered for issue-1-.

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, SupervisorLabel) {
		t.Fatalf("a review with no PR must escalate: %v", got)
	}
}

// A PR that merged while the gate was waiting must not be handed to the
// reviewer: there is nothing left to review or to block.
func TestCIPassSkipsReviewForMergedPR(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-ci-pending")
	r := reviewRunner(t, f)
	delete(f.prsByPrefix, "issue-1-") // merged PRs are not in the open-PR listing
	if err := r.store(1).Set(codePRNumberKey, "7"); err != nil {
		t.Fatal(err)
	}
	f.prDetails[7] = &tracker.PRDetail{Number: 7, State: "merged", Merged: true}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	got := labelsOf(f, 1)
	if contains(got, "loop/review") || contains(got, "loop/review-in-process") {
		t.Fatalf("a merged PR must not be routed to the review step: %v", got)
	}
	if !contains(got, "loop/code-done") {
		t.Fatalf("a merged PR should reach the code terminal state: %v", got)
	}
}

// The point of the review step: it runs on a different agent than the one
// that wrote the code. The prompt's tool: selects it, and it wins over the
// issue's own tool label — one issue carries the same labels through every
// phase, so a label alone can never express "code on Claude, review on
// Gemini" (issue #1373).
func TestReviewRunsOnThePromptsTool(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/review", "ai/openrouter")
	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	review := prReviewPrompt()
	review.Tool = "gemini"
	r.Repo.Prompts = []*config.Prompt{codeGatedToReviewPrompt(), review}
	f.prsByPrefix["issue-1-"] = &tracker.PR{
		Number: 7, Head: "issue-1-foo", Base: "main", HeadSHA: "abc123",
		HTMLURL: "https://forge.example/pr/7",
	}
	cfg, err := agent.ParseConfig([]byte(
		"agent: claude\nglobalArgs: [--approve-all]\n" +
			"tools:\n" +
			"  - {name: openrouter, label: ai/openrouter, agent: codex}\n" +
			"  - {name: gemini, label: ai/gemini, agent: gemini}\n"))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	r.Acpx = cfg
	d := &recordingDispatcher{}
	r.Dispatcher = d

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if d.lastConfig == nil {
		t.Fatal("the review was never dispatched")
	}
	if d.lastConfig.Agent != "gemini" {
		t.Errorf("review ran on %q, want %q (the prompt's tool)", d.lastConfig.Agent, "gemini")
	}
}

// The PR the reviewer must look at is named in its prompt: the per-issue
// clone is reset to the base branch on every start, so an agent left to guess
// would review the wrong tree and find nothing.
func TestReviewPromptCarriesThePR(t *testing.T) {
	pr := &tracker.PR{Number: 7, Head: "issue-1-foo", Base: "main", HTMLURL: "https://forge.example/pr/7"}
	got := reviewPRSection(pr, "main")
	for _, want := range []string{"#7", "issue-1-foo", "main"} {
		if !strings.Contains(got, want) {
			t.Errorf("review PR section is missing %q:\n%s", want, got)
		}
	}
	// A freshly-seeded per-issue clone is made with "git clone --local" from
	// the shared cache, which maps only the cache's local heads — so the PR's
	// branch is not present even as origin/<head>, and an instruction to check
	// out origin/<head> fails with "not a commit". The fetch is the fix.
	if !strings.Contains(got, "git fetch origin issue-1-foo") {
		t.Errorf("the reviewer must be told to fetch the branch first:\n%s", got)
	}
	if strings.Contains(got, "origin/issue-1-foo") {
		t.Errorf("origin/<head> is not guaranteed to exist in a fresh clone:\n%s", got)
	}
	// It has push credentials; it must be told not to use them.
	if !strings.Contains(got, "do not push") {
		t.Errorf("the reviewer must be told not to push:\n%s", got)
	}
}

// The hand-back instruction has the same problem: cleanup() removed the clone
// on the changes-requested transition, so the coding agent starts on a fresh
// base-branch checkout with no ref for its own PR.
func TestReviewFindingsSectionTellsTheCoderToFetch(t *testing.T) {
	got := reviewFindingsSection("1. foo.go:10 leaks a handle.", "issue-1-foo", 1, 2)
	for _, want := range []string{"round 1 of 2", "git fetch origin issue-1-foo", "leaks a handle"} {
		if !strings.Contains(got, want) {
			t.Errorf("findings section is missing %q:\n%s", want, got)
		}
	}
}

// A review that produced no final message has no verdict and no reasoning. An
// "approve" on it would advance the PR to the merge step with nothing on
// record, so it must be rejected outright.
func TestReviewWithEmptyMessageIsRejected(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/review-in-process")
	r := reviewRunner(t, f)
	if err := r.store(1).Set(codePRNumberKey, "7"); err != nil {
		t.Fatal(err)
	}
	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "node"}); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(1).CreateRun(now())
	if err != nil {
		t.Fatal(err)
	}
	// A tool-heavy run that emitted no assistant message: it still counts as a
	// SUCCESS (a terminal result plus output tokens), so the generic
	// empty-output failure path does not catch it — only the ReviewsPR guard
	// does. Without that guard the "approve" route below merges a change with
	// no review whatsoever on record.
	out := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"usage_update","used":100,"size":200000,"_meta":{"usage":{"inputTokens":1000,"outputTokens":50}}}}}` + "\n" +
		`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"<!-- loop-route: approve -->"}}}}` + "\n" +
		`{"jsonrpc":"2.0","id":"1","result":{"stopReason":"end_turn"}}` + "\n"
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	got := labelsOf(f, 1)
	if !contains(got, SupervisorLabel) {
		t.Fatalf("an empty review must escalate: %v", got)
	}
	if contains(got, "loop/code-done") {
		t.Fatalf("an empty review must never reach the merge step: %v", got)
	}
}

// The findings belong to the prompt the route targeted. A human who moves the
// issue somewhere else must not have that prompt handed "address every point
// below on the same branch and push" — nor have the findings consumed before
// the coding agent ever sees them.
func TestReviewFindingsOnlyGoToTheTargetedPrompt(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan")
	r := reviewRunner(t, f)
	st := r.store(1)
	for k, v := range map[string]string{
		reviewFindingsKey:       "1. foo.go:10 leaks a handle.",
		reviewFindingsForKey:    "loop/code",
		reviewFindingsBranchKey: "issue-1-foo",
		reviewFindingsBudgetKey: "2",
		reviewCyclesKey:         "1",
	} {
		if err := st.Set(k, v); err != nil {
			t.Fatal(err)
		}
	}
	planPrompt := &config.Prompt{
		Name: "plan", InputLabel: "loop/plan", InProcessLabel: "loop/plan-in-process",
		OutputLabel: "loop/plan-done", Body: "plan it",
	}

	section, err := r.pendingReviewFindings(planPrompt, 1)
	if err != nil {
		t.Fatal(err)
	}
	if section != "" {
		t.Fatalf("the planner must not receive coding findings:\n%s", section)
	}
	if _, ok, _ := st.Get(reviewFindingsKey); !ok {
		t.Fatal("the findings must survive for the prompt they were routed to")
	}

	section, err = r.pendingReviewFindings(codeGatedToReviewPrompt(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(section, "leaks a handle") {
		t.Fatalf("the coding prompt must receive the findings:\n%s", section)
	}
}

// finishOne is re-entrant: a failed SetLabels leaves the run to be finished
// again next tick. Booking the same verdict twice would spend a review cycle
// per tick until the budget escalated an issue whose reviewer asked for
// changes exactly once.
func TestReviewVerdictIsBookedOncePerRun(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/review-in-process")
	r := reviewRunner(t, f)
	st := r.store(1)
	if err := st.Set(codePRNumberKey, "7"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateRun(now()); err != nil {
		t.Fatal(err)
	}
	r.stats = newTickStats() // normally set per tick by Run
	issue := *f.issues[1]
	p := prReviewPrompt()

	for i := range 3 {
		escalated, err := r.applyReviewRoute(context.Background(), p, issue,
			"changes-requested", "loop/code", "1. fix it")
		if err != nil {
			t.Fatalf("attempt %d: %v", i, err)
		}
		if escalated {
			t.Fatalf("attempt %d escalated: the same run's verdict was counted again", i)
		}
	}
	if n, _ := readCounter(st, reviewCyclesKey); n != 1 {
		t.Fatalf("review cycles = %d, want 1 after three finishes of the same run", n)
	}
}

// A review that ends without one of the three verdict markers has not decided
// anything. Parking it on the review prompt's own output label would strand
// the issue in a state no poll acts on, so it goes to a human instead.
func TestReviewWithoutVerdictEscalates(t *testing.T) {
	for _, text := range []string{
		"I looked at it and I am not sure.",
		// `none` is no verdict either (issue #1483).
		"I looked at it and I am not sure.\\n\\n<!-- loop-route: none -->",
	} {
		testReviewWithoutVerdictEscalates(t, text)
	}
}

func testReviewWithoutVerdictEscalates(t *testing.T, text string) {
	t.Helper()
	f := newFake()
	f.add(1, "guettli", "open", "loop/review-in-process")
	r := reviewRunner(t, f)
	if err := r.store(1).Set(codePRNumberKey, "7"); err != nil {
		t.Fatal(err)
	}

	finishReviewWith(t, f, r, text)

	got := labelsOf(f, 1)
	if !contains(got, SupervisorLabel) {
		t.Fatalf("a review with no verdict must escalate: %v", got)
	}
	if contains(got, "loop/review-done") {
		t.Fatalf("a review with no verdict must not park on the review terminus: %v", got)
	}
	// The reviewer's notes still reach the PR, so the human has them.
	if len(f.comments[7]) == 0 || !strings.Contains(f.comments[7][0], "I am not sure") {
		t.Fatalf("the review notes must still be posted on the PR: %v", f.comments[7])
	}
}

// A route target that another prompt owns as one of its own state labels must
// be ensured with that owner's description only. Ensuring it a second time
// with the route's description would make the label's description on the
// forge alternate between the two every backstop window — and the review
// prompt routes to the coding prompt's labels, so this is the normal case.
func TestEnsureLabelsDoesNotRedescribeOwnedRouteTargets(t *testing.T) {
	f := newFake()
	r := reviewRunner(t, f)

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !f.ensured["loop/code-done"] || !f.ensured["loop/review-done"] {
		t.Fatalf("both prompts' output labels must be ensured: %v", f.ensured)
	}
	desc := f.labelDesc["loop/code-done"]
	if strings.Contains(desc, "review") {
		t.Fatalf("loop/code-done must keep the coding prompt's own description, got %q", desc)
	}
}

// maxReviewCycles: 0 means "never hand back" — a changes-requested verdict
// escalates on the spot, matching how every sibling budget reads zero.
func TestReviewZeroCycleBudgetEscalatesImmediately(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/review-in-process")
	r := newRunner(t, f, stub(t, "sleep 0.1\ntrue"))
	review := prReviewPrompt()
	review.MaxReviewCycles = 0
	r.Repo.Prompts = []*config.Prompt{codeGatedToReviewPrompt(), review}
	f.prsByPrefix["issue-1-"] = &tracker.PR{
		Number: 7, Head: "issue-1-foo", Base: "main", HeadSHA: "abc123",
		HTMLURL: "https://forge.example/pr/7",
	}
	if err := r.store(1).Set(codePRNumberKey, "7"); err != nil {
		t.Fatal(err)
	}

	finishReviewWith(t, f, r, "Needs work.\\n\\n<!-- loop-route: changes-requested -->")

	got := labelsOf(f, 1)
	if !contains(got, SupervisorLabel) {
		t.Fatalf("a zero cycle budget must escalate on the first hand-back: %v", got)
	}
	if _, ok, _ := r.store(1).Get(reviewFindingsKey); ok {
		t.Fatal("no findings should be stashed when the budget forbids a hand-back")
	}
}

// FindPRByBranchPrefix only returns OPEN PRs, so a PR merged by hand while the
// issue waited its turn at loop/review looks identical to "the agent never
// opened one". Escalating that would hand a human an issue whose work has
// already landed.
func TestReviewSkippedWhenPRAlreadyMerged(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/review")
	r := reviewRunner(t, f)
	delete(f.prsByPrefix, "issue-1-") // merged PRs are not in the open-PR listing
	if err := r.store(1).Set(codePRNumberKey, "7"); err != nil {
		t.Fatal(err)
	}
	f.prDetails[7] = &tracker.PRDetail{Number: 7, State: "merged", Merged: true}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	got := labelsOf(f, 1)
	if contains(got, SupervisorLabel) {
		t.Fatalf("an already-merged PR must not escalate: %v", got)
	}
	if !contains(got, "loop/code-done") {
		t.Fatalf("an already-merged PR should land in the coding prompt's terminal state: %v", got)
	}
}

// Issue #1572: a review that puts its marker on its own line ABOVE the
// numbered findings is still a changes-requested verdict, not "no verdict"
// (which escalated the issue and bumped the session generation).
func TestReviewMidTextMarkerIsAVerdict(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/review-in-process")
	r := reviewRunner(t, f)
	if err := r.store(1).Set(codePRNumberKey, "7"); err != nil {
		t.Fatal(err)
	}

	finishReviewWith(t, f, r, "One defect.\\n\\n<!-- loop-route: changes-requested -->\\n1. foo.go:10 leaks a file handle.")

	got := labelsOf(f, 1)
	if contains(got, SupervisorLabel) {
		t.Fatalf("a mid-text own-line marker is a verdict, not an escalation: %v", got)
	}
	if !contains(got, "loop/code") && !contains(got, "loop/code-in-process") {
		t.Fatalf("changes-requested should hand back to the coding prompt: %v", got)
	}
	findings, _, _ := r.store(1).Get(reviewFindingsKey)
	if !strings.Contains(findings, "leaks a file handle") || strings.Contains(findings, "loop-route") {
		t.Fatalf("findings must keep the list and drop the marker: %q", findings)
	}
}

// A review that only echoes example markers inside a code fence made no
// decision and still goes to a human.
func TestReviewFencedMarkerIsNoVerdict(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/review-in-process")
	r := reviewRunner(t, f)
	if err := r.store(1).Set(codePRNumberKey, "7"); err != nil {
		t.Fatal(err)
	}

	finishReviewWith(t, f, r, "I cannot decide. The markers are:\\n```\\n<!-- loop-route: approve -->\\n```\\nPlease look.")

	if got := labelsOf(f, 1); !contains(got, SupervisorLabel) {
		t.Fatalf("a fenced example marker is not a verdict: %v", got)
	}
}
