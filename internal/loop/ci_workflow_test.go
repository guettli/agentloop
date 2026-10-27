package loop

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/lock"
	"github.com/guettli/agentloop/internal/tracker"
)

// errRerunRefused models the forge rejecting a rerun request (e.g. the
// rerun window has expired, or the token lacks permission). Its identity
// is what tests care about — the message is not asserted.
var errRerunRefused = errors.New("rerun refused by forge")

// TestCheckCIWorkflowsRerunsBeforeFiling verifies that a first-attempt
// failure triggers a "re-run failed jobs" call and does NOT file an issue.
// Most CI failures on this project turn out to be transient flakes; filing
// straight away burns a full agent run to conclude "click rerun" (issue
// #830), so we let the re-run's outcome on a later tick decide.
func TestCheckCIWorkflowsRerunsBeforeFiling(t *testing.T) {
	f := newFake()
	f.workflowRuns = []tracker.WorkflowRun{
		{WorkflowName: "build", RunID: 1, RunAttempt: 1, Conclusion: "failure", HTMLURL: "https://example.test/runs/1"},
	}
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{planPrompt(), codePrompt()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if r.stats.ciWorkflowIssuesCreated != 0 {
		t.Fatalf("ciWorkflowIssuesCreated = %d, want 0 (a first-attempt failure must re-run, not file)", r.stats.ciWorkflowIssuesCreated)
	}
	if r.stats.ciWorkflowRerunsTriggered != 1 {
		t.Fatalf("ciWorkflowRerunsTriggered = %d, want 1", r.stats.ciWorkflowRerunsTriggered)
	}
	if _, ok := f.issues[1000]; ok {
		t.Fatalf("first-attempt failure must not open an issue, got %v", issueNumbers(f))
	}
	if len(f.rerunFailedRuns) != 1 || f.rerunFailedRuns[0] != 1 {
		t.Fatalf("rerunFailedRuns = %v, want [1]", f.rerunFailedRuns)
	}
	// The dedup marker label is still ensured because a reproduced failure
	// on the next tick will need it — registration should not depend on
	// this tick's outcome.
	if !f.ensured[config.CIFailureLabel] {
		t.Fatalf("ensureLabels did not register %q", config.CIFailureLabel)
	}
}

// TestCheckCIWorkflowsFilesOnReproducedFailure verifies that a workflow
// that failed a second time (RunAttempt >= 2) files the tracking issue as
// before, and that the body records the failure was reproduced on a
// re-run — materially more useful to whoever picks it up than "the most
// recent run failed".
func TestCheckCIWorkflowsFilesOnReproducedFailure(t *testing.T) {
	f := newFake()
	f.workflowRuns = []tracker.WorkflowRun{
		{WorkflowName: "build", RunID: 1, RunAttempt: 2, Conclusion: "failure", HTMLURL: "https://example.test/runs/1"},
	}
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{planPrompt(), codePrompt()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if r.stats.ciWorkflowIssuesCreated != 1 {
		t.Fatalf("ciWorkflowIssuesCreated = %d, want 1 (reproduced failure must file)", r.stats.ciWorkflowIssuesCreated)
	}
	if r.stats.ciWorkflowRerunsTriggered != 0 {
		t.Fatalf("ciWorkflowRerunsTriggered = %d, want 0 (already re-run)", r.stats.ciWorkflowRerunsTriggered)
	}
	if len(f.rerunFailedRuns) != 0 {
		t.Fatalf("RerunFailedJobs called for an already-re-run run: %v", f.rerunFailedRuns)
	}
	got, ok := f.issues[1000]
	if !ok {
		t.Fatalf("expected issue 1000 to exist, issues = %v", issueNumbers(f))
	}
	wantTitle := "CI workflow failed: build"
	if got.Title != wantTitle {
		t.Fatalf("title = %q, want %q", got.Title, wantTitle)
	}
	if !contains(labelNames(*got), "loop/code") {
		t.Fatalf("labels = %v, missing loop/code", labelNames(*got))
	}
	if !contains(labelNames(*got), config.CIFailureLabel) {
		t.Fatalf("labels = %v, missing %s", labelNames(*got), config.CIFailureLabel)
	}
	if !strings.Contains(got.Body, "https://example.test/runs/1") {
		t.Fatalf("body should reference run URL, got %q", got.Body)
	}
	// The reproduced marker is the whole point of this issue: without it a
	// reviewer sees the same body they always saw and cannot tell "the
	// runner blipped once" apart from "this build is genuinely broken".
	if !strings.Contains(got.Body, "reproduced on a re-run") {
		t.Fatalf("body should note the failure was reproduced on re-run, got %q", got.Body)
	}
	if !f.ensured[config.CIFailureLabel] {
		t.Fatalf("ensureLabels did not register %q", config.CIFailureLabel)
	}
}

// TestCheckCIWorkflowsFilesWhenRerunTriggerFails verifies the fallback:
// when the forge refuses the "rerun failed jobs" call (e.g. the rerun
// window has expired, the token lacks permission), checkCIWorkflows still
// files the issue so a genuine breakage reaches a human. Silently
// swallowing a failure whose rerun could not be triggered would defeat the
// point of the feature.
func TestCheckCIWorkflowsFilesWhenRerunTriggerFails(t *testing.T) {
	f := newFake()
	f.rerunFailedErr = errRerunRefused
	f.workflowRuns = []tracker.WorkflowRun{
		{WorkflowName: "build", RunID: 1, RunAttempt: 1, Conclusion: "failure", HTMLURL: "https://example.test/runs/1"},
	}
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{planPrompt(), codePrompt()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if r.stats.ciWorkflowIssuesCreated != 1 {
		t.Fatalf("ciWorkflowIssuesCreated = %d, want 1 (rerun refused must fall back to filing)", r.stats.ciWorkflowIssuesCreated)
	}
	got, ok := f.issues[1000]
	if !ok {
		t.Fatalf("expected issue 1000 to exist, issues = %v", issueNumbers(f))
	}
	// The fallback body must NOT claim the failure was reproduced — no
	// re-run happened. This keeps the "reproduced" signal honest.
	if strings.Contains(got.Body, "reproduced on a re-run") {
		t.Fatalf("body should not claim reproduction when the rerun was refused, got %q", got.Body)
	}
}

// TestCheckCIWorkflowsFilesWhenRerunForbidden verifies the actions:write gap
// (issue #1239): when the rerun-failed-jobs call returns a 403 (the token
// lacks actions:write), checkCIWorkflows still falls through to filing the
// tracking issue AND logs the distinct "token lacks actions:write" line, so the
// recurrence reads as a permission problem rather than "#830 isn't working".
func TestCheckCIWorkflowsFilesWhenRerunForbidden(t *testing.T) {
	logs := captureLog(t)
	f := newFake()
	f.rerunFailedErr = fmt.Errorf("%w on o/r run 1", tracker.ErrRerunForbidden)
	f.workflowRuns = []tracker.WorkflowRun{
		{WorkflowName: "build", RunID: 1, RunAttempt: 1, Conclusion: "failure", HTMLURL: "https://example.test/runs/1"},
	}
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{planPrompt(), codePrompt()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if r.stats.ciWorkflowIssuesCreated != 1 {
		t.Fatalf("ciWorkflowIssuesCreated = %d, want 1 (a forbidden rerun must fall back to filing)", r.stats.ciWorkflowIssuesCreated)
	}
	if r.stats.ciWorkflowRerunsTriggered != 0 {
		t.Fatalf("ciWorkflowRerunsTriggered = %d, want 0 (the rerun was refused)", r.stats.ciWorkflowRerunsTriggered)
	}
	if !strings.Contains(logs.String(), "token lacks actions:write") {
		t.Fatalf("expected the distinct actions:write diagnostic in the log, got %q", logs.String())
	}
}

// TestCheckCIWorkflowsFlakeRecovered verifies that a successful re-run
// (RunAttempt >= 2, conclusion "success") is counted as a recovered flake:
// no issue is filed, and the stats counter goes up so a workflow that keeps
// needing a re-run stays visible.
func TestCheckCIWorkflowsFlakeRecovered(t *testing.T) {
	f := newFake()
	f.workflowRuns = []tracker.WorkflowRun{
		{WorkflowName: "build", RunID: 1, RunAttempt: 2, Conclusion: "success", HTMLURL: "https://example.test/runs/1"},
	}
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{planPrompt(), codePrompt()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if r.stats.ciWorkflowIssuesCreated != 0 {
		t.Fatalf("ciWorkflowIssuesCreated = %d, want 0 (successful re-run is a recovered flake)", r.stats.ciWorkflowIssuesCreated)
	}
	if r.stats.ciWorkflowFlakesRecovered != 1 {
		t.Fatalf("ciWorkflowFlakesRecovered = %d, want 1", r.stats.ciWorkflowFlakesRecovered)
	}
	if _, ok := f.issues[1000]; ok {
		t.Fatalf("recovered flake must not open an issue, got %v", issueNumbers(f))
	}
}

// TestCheckCIWorkflowsDedupesAgainstOpenIssue verifies that a second
// failing tick for the same workflow does NOT open a duplicate issue while
// the first one is still open. The reproduced-on-re-run failure is the
// path that reaches CreateIssue, so the fixture models that state.
// By the time the dedup query runs on a later tick the issue's loop/code
// label has typically already been promoted to loop/code-in-process by
// start(), so the fixture mirrors that with a live lock; the marker label
// (and not the loop/* state) is what carries dedup.
func TestCheckCIWorkflowsDedupesAgainstOpenIssue(t *testing.T) {
	f := newFake()
	f.add(7, "guettli", "open", "loop/code-in-process", config.CIFailureLabel)
	f.issues[7].Title = "CI workflow failed: build"
	f.workflowRuns = []tracker.WorkflowRun{
		{WorkflowName: "build", RunID: 9, RunAttempt: 2, Conclusion: "failure", HTMLURL: "https://example.test/runs/9"},
	}
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{planPrompt(), codePrompt()}
	// A live lock keeps finish() and reconcile from acting on issue 7,
	// which would otherwise try to read a missing run output or flag the
	// lock as orphaned and pull the test off the dedup path under test.
	if err := lock.Write(r.lockPath(7), liveProc(t)); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if r.stats.ciWorkflowIssuesCreated != 0 {
		t.Fatalf("ciWorkflowIssuesCreated = %d, want 0 (dedup)", r.stats.ciWorkflowIssuesCreated)
	}
	if _, ok := f.issues[1000]; ok {
		t.Fatalf("dedup failed: a new issue (#1000) was created despite the open tracker")
	}
}

// TestCheckCIWorkflowsSkipsNonFailingRuns verifies that a workflow whose
// most recent run succeeded does not produce any issue, even when other
// workflows on the repository failed. The failing workflow is set at
// RunAttempt=2 so it takes the file-on-reproduction path; the successful
// workflow's RunAttempt=1 is the ordinary "green" state that must not be
// treated as a recovered flake.
func TestCheckCIWorkflowsSkipsNonFailingRuns(t *testing.T) {
	f := newFake()
	f.workflowRuns = []tracker.WorkflowRun{
		{WorkflowName: "build", RunID: 1, RunAttempt: 1, Conclusion: "success", HTMLURL: "https://example.test/runs/1"},
		{WorkflowName: "test", RunID: 2, RunAttempt: 2, Conclusion: "failure", HTMLURL: "https://example.test/runs/2"},
		{WorkflowName: "lint", RunID: 3, RunAttempt: 1, Conclusion: "cancelled", HTMLURL: "https://example.test/runs/3"},
		{WorkflowName: "deploy", RunID: 4, RunAttempt: 1, Conclusion: "", HTMLURL: "https://example.test/runs/4"}, // in-progress
	}
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{planPrompt(), codePrompt()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if r.stats.ciWorkflowIssuesCreated != 1 {
		t.Fatalf("ciWorkflowIssuesCreated = %d, want 1 (only \"test\" failed)", r.stats.ciWorkflowIssuesCreated)
	}
	if r.stats.ciWorkflowFlakesRecovered != 0 {
		t.Fatalf("ciWorkflowFlakesRecovered = %d, want 0 (a first-attempt success is not a recovered flake)", r.stats.ciWorkflowFlakesRecovered)
	}
	got, ok := f.issues[1000]
	if !ok {
		t.Fatalf("expected issue 1000 to exist")
	}
	if got.Title != "CI workflow failed: test" {
		t.Fatalf("title = %q, want \"CI workflow failed: test\"", got.Title)
	}
}

// TestCheckCIWorkflowsRequiresCodePrompt verifies that the per-tick CI
// workflow check is a no-op when the loop has no prompt to consume the
// issues — opening unconsumable issues would be noise.
func TestCheckCIWorkflowsRequiresCodePrompt(t *testing.T) {
	f := newFake()
	f.workflowRuns = []tracker.WorkflowRun{
		{WorkflowName: "build", RunID: 1, RunAttempt: 2, Conclusion: "failure"},
	}
	r := newRunner(t, f, "")
	// Only the plan prompt — no code prompt, no "loop/code" InputLabel.

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if r.stats.ciWorkflowIssuesCreated != 0 {
		t.Fatalf("ciWorkflowIssuesCreated = %d, want 0 (no code prompt)", r.stats.ciWorkflowIssuesCreated)
	}
	if _, ok := f.issues[1000]; ok {
		t.Fatalf("should not have created an issue when no code prompt is configured")
	}
	// And the marker label must NOT have been registered (it would only
	// confuse a reader inspecting the repository's labels).
	if f.ensured[config.CIFailureLabel] {
		t.Fatalf("ensureLabels registered %q despite no code prompt being configured", config.CIFailureLabel)
	}
}

// TestCheckCIWorkflowsClosedDuplicateDoesNotDedup verifies the documented
// re-open semantics: when the previous tracking issue was closed (perhaps
// without actually fixing CI), a new reproduced-on-re-run failing tick
// opens a fresh issue. Without this, a workflow that broke again after a
// misguided close would silently stop being reported.
func TestCheckCIWorkflowsClosedDuplicateDoesNotDedup(t *testing.T) {
	f := newFake()
	f.add(7, "guettli", "closed", config.CIFailureLabel)
	f.issues[7].Title = "CI workflow failed: build"
	f.workflowRuns = []tracker.WorkflowRun{
		{WorkflowName: "build", RunID: 9, RunAttempt: 2, Conclusion: "failure"},
	}
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{planPrompt(), codePrompt()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if r.stats.ciWorkflowIssuesCreated != 1 {
		t.Fatalf("ciWorkflowIssuesCreated = %d, want 1 (closed issue must not dedup)", r.stats.ciWorkflowIssuesCreated)
	}
}

// TestCheckCIWorkflowsMarkerSurvivesStateTransition verifies that the
// CIFailureLabel marker, since it is outside the loop/ namespace, survives
// the full loop/code -> loop/code-in-process -> loop/code-done chain that
// the code prompt walks the issue through. If the marker were stripped on
// any of those transitions, the next failing tick would re-create a
// duplicate issue once CI remained broken.
func TestCheckCIWorkflowsMarkerSurvivesStateTransition(t *testing.T) {
	f := newFake()
	// The issue is freshly opened by checkCIWorkflows: it carries the
	// code prompt's InputLabel plus the CIFailureLabel dedup marker.
	f.add(7, "guettli", "open", "loop/code", config.CIFailureLabel)
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{planPrompt(), codePrompt()}

	// Walk every transition the code prompt would drive the issue through.
	// Each step uses withLoopLabel, the same helper every production
	// transition uses, so the test stays decoupled from prompt-loop wiring.
	prev := "loop/code"
	for _, target := range []string{"loop/code-in-process", "loop/code-done"} {
		if err := r.Tracker.SetLabels(context.Background(), 7, withLoopLabel(*f.issues[7], target)); err != nil {
			t.Fatalf("SetLabels %q: %v", target, err)
		}
		got := labelNames(*f.issues[7])
		if !contains(got, config.CIFailureLabel) {
			t.Fatalf("CIFailureLabel was stripped on transition to %q: %v", target, got)
		}
		if !contains(got, target) {
			t.Fatalf("expected %q after transition, got %v", target, got)
		}
		if contains(got, prev) {
			t.Fatalf("expected %q to be removed after transition to %q, got %v", prev, target, got)
		}
		if n := len(loopLabels(*f.issues[7])); n != 1 {
			t.Fatalf("expected exactly one loop/* label after transition to %q, got %d (%v)", target, n, got)
		}
		prev = target
	}
}

// TestCheckCIWorkflowsBodyLinksPRAndIssue verifies that when the failing run
// was triggered by a pull_request event, the tracking issue's body carries
// both a link to that PR and — parsed from the PR body's "Closes #N"
// reference — a link to the originating issue. Without these links whoever
// reads the tracking issue has to hunt through the run's URL to find the
// PR, and from there through the PR body to find the issue (issue #869).
func TestCheckCIWorkflowsBodyLinksPRAndIssue(t *testing.T) {
	f := newFake()
	// A PR that closes issue #42, mirroring the shape agentloop's own
	// issue-link block produces at the top of every code PR's body.
	f.prsByNumber[57] = &fakePR{
		Number:  57,
		Head:    "issue-42-fix",
		HTMLURL: "https://example.test/pr/57",
		Body:    "<!-- agentloop:issue-link -->\nCloses #42 — Broken thing\n<!-- /agentloop:issue-link -->\n\nSome description.",
	}
	f.workflowRuns = []tracker.WorkflowRun{
		{WorkflowName: "build", RunID: 1, RunAttempt: 2, Conclusion: "failure", HTMLURL: "https://example.test/runs/1", PRNumber: 57},
	}
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{planPrompt(), codePrompt()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	got, ok := f.issues[1000]
	if !ok {
		t.Fatalf("expected issue 1000 to exist, issues = %v", issueNumbers(f))
	}
	if !strings.Contains(got.Body, "PR: #57") {
		t.Fatalf("body should link the failing PR as #57, got %q", got.Body)
	}
	if !strings.Contains(got.Body, "Issue: #42") {
		t.Fatalf("body should link the originating issue as #42, got %q", got.Body)
	}
}

// TestCheckCIWorkflowsBodyOmitsPRLinkWithoutPR verifies the push-to-default
// case: when a workflow run has no associated pull_request (e.g. the run was
// triggered by a push to main, a schedule, or workflow_dispatch), the
// tracking issue's body must not carry a "PR: #0" line — the previous
// behaviour of a plain run-URL body is preserved.
func TestCheckCIWorkflowsBodyOmitsPRLinkWithoutPR(t *testing.T) {
	f := newFake()
	f.workflowRuns = []tracker.WorkflowRun{
		{WorkflowName: "build", RunID: 1, RunAttempt: 2, Conclusion: "failure", HTMLURL: "https://example.test/runs/1"},
	}
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{planPrompt(), codePrompt()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	got, ok := f.issues[1000]
	if !ok {
		t.Fatalf("expected issue 1000 to exist, issues = %v", issueNumbers(f))
	}
	if strings.Contains(got.Body, "PR:") {
		t.Fatalf("body must not carry a PR line when the run has no PR: %q", got.Body)
	}
	if strings.Contains(got.Body, "Issue:") {
		t.Fatalf("body must not carry an Issue line when the run has no PR: %q", got.Body)
	}
}

// TestCheckCIWorkflowsBodyOmitsIssueLinkWithoutCloses verifies that a PR
// whose body carries no "Closes #N" reference yields a body with the PR
// link only — we do not invent an issue number when the PR does not
// self-declare one.
func TestCheckCIWorkflowsBodyOmitsIssueLinkWithoutCloses(t *testing.T) {
	f := newFake()
	f.prsByNumber[57] = &fakePR{
		Number:  57,
		Head:    "chore/rename-thing",
		HTMLURL: "https://example.test/pr/57",
		Body:    "A chore PR with no issue linkage.",
	}
	f.workflowRuns = []tracker.WorkflowRun{
		{WorkflowName: "build", RunID: 1, RunAttempt: 2, Conclusion: "failure", HTMLURL: "https://example.test/runs/1", PRNumber: 57},
	}
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{planPrompt(), codePrompt()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	got, ok := f.issues[1000]
	if !ok {
		t.Fatalf("expected issue 1000 to exist, issues = %v", issueNumbers(f))
	}
	if !strings.Contains(got.Body, "PR: #57") {
		t.Fatalf("body should link the failing PR, got %q", got.Body)
	}
	if strings.Contains(got.Body, "Issue:") {
		t.Fatalf("body must not carry an Issue line when the PR has no Closes reference: %q", got.Body)
	}
}

// TestParseClosesIssueNumber covers the phrasings GitHub honours as the
// "closes #N" linkage. Anything not matching a supported keyword yields 0
// so the caller falls back to filing the tracking issue without an issue
// link (rather than pointing at a bystander number).
func TestParseClosesIssueNumber(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want int
	}{
		{"empty", "", 0},
		{"closes", "Closes #42", 42},
		{"closes-lower", "closes #42", 42},
		{"closed", "Closed #7", 7},
		{"fix", "fix #12", 12},
		{"fixes", "Fixes #123", 123},
		{"fixed", "fixed #99", 99},
		{"resolves", "Resolves #101", 101},
		{"resolved", "resolved #202", 202},
		{"em-dash-suffix", "Closes #42 — Some title", 42},
		{"colon", "Closes: #42", 42},
		{"embedded", "This PR closes #42, which was flaky.", 42},
		{"first-of-many", "Closes #42\nCloses #43", 42},
		{"managed-block", "<!-- agentloop:issue-link -->\nCloses #321 — Title\n<!-- /agentloop:issue-link -->", 321},
		{"unrelated", "Bumps some dep.", 0},
		{"bare-hash", "See #42 for context.", 0},
		{"unclosed-prose", "The unclosed session was reopened", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseClosesIssueNumber(tc.body); got != tc.want {
				t.Errorf("parseClosesIssueNumber(%q) = %d, want %d", tc.body, got, tc.want)
			}
		})
	}
}

// TestCheckCIWorkflowsClosesRecoveredIssue verifies the mirror of the create
// path (issue #988): once the workflow's most-recent run is green again, the
// open ci-failure tracking issue is closed with a comment naming the run that
// recovered. Without this the stale issue outlives its cause, burns an agent
// run finding nothing to fix, and misleads the no-PR watchdog. The run is at
// RunAttempt=2 (a failure that recovered on a re-run) — the exact shape that
// filed the issue in the first place. The run is a push on the default branch,
// which is the only shape the close honours (issue #1490).
func TestCheckCIWorkflowsClosesRecoveredIssue(t *testing.T) {
	f := newFake()
	f.add(7, "guettli", "open", config.CIFailureLabel)
	f.issues[7].Title = "CI workflow failed: build"
	f.workflowRuns = []tracker.WorkflowRun{
		{WorkflowName: "build", RunID: 9, RunAttempt: 2, Conclusion: "success", HTMLURL: "https://example.test/runs/9", HeadBranch: "main", Event: "push"},
	}
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{planPrompt(), codePrompt()}
	r.stats = newTickStats()

	if err := r.checkCIWorkflows(context.Background()); err != nil {
		t.Fatalf("checkCIWorkflows: %v", err)
	}
	if len(f.closed) != 1 || f.closed[0] != 7 {
		t.Fatalf("closed = %v, want [7]", f.closed)
	}
	if f.issues[7].State != "closed" {
		t.Fatalf("issue 7 state = %q, want closed", f.issues[7].State)
	}
	if r.stats.ciWorkflowIssuesClosed != 1 {
		t.Fatalf("ciWorkflowIssuesClosed = %d, want 1", r.stats.ciWorkflowIssuesClosed)
	}
	if got := f.comments[7]; len(got) != 1 || !strings.Contains(got[0], "https://example.test/runs/9") {
		t.Fatalf("closing comment = %v, want one comment linking the recovered run", got)
	}
	if r.stats.ciWorkflowIssuesCreated != 0 {
		t.Fatalf("ciWorkflowIssuesCreated = %d, want 0 (a green run must not file)", r.stats.ciWorkflowIssuesCreated)
	}
}

// TestCheckCIWorkflowsClosesOnRecoveryAtAttemptOne verifies that a plain
// first-attempt green run (the fix was pushed and CI passed straight away,
// not via a re-run) also closes the tracking issue — the close path must not
// be gated on the RunAttempt>=2 flake-recovery branch.
func TestCheckCIWorkflowsClosesOnRecoveryAtAttemptOne(t *testing.T) {
	f := newFake()
	f.add(7, "guettli", "open", config.CIFailureLabel)
	f.issues[7].Title = "CI workflow failed: build"
	f.workflowRuns = []tracker.WorkflowRun{
		{WorkflowName: "build", RunID: 9, RunAttempt: 1, Conclusion: "success", HTMLURL: "https://example.test/runs/9", HeadBranch: "main", Event: "push"},
	}
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{planPrompt(), codePrompt()}
	r.stats = newTickStats()

	if err := r.checkCIWorkflows(context.Background()); err != nil {
		t.Fatalf("checkCIWorkflows: %v", err)
	}
	if len(f.closed) != 1 || f.closed[0] != 7 {
		t.Fatalf("closed = %v, want [7]", f.closed)
	}
	if r.stats.ciWorkflowIssuesClosed != 1 {
		t.Fatalf("ciWorkflowIssuesClosed = %d, want 1", r.stats.ciWorkflowIssuesClosed)
	}
}

// TestCheckCIWorkflowsDoesNotCloseInProcessIssue verifies that a tracking
// issue held mid-run by the code prompt (carrying its InProcessLabel) is left
// open even when the workflow recovers: closing it would yank the branch out
// from under a running agent, and the run will settle the issue's fate on its
// own (issue #988).
func TestCheckCIWorkflowsDoesNotCloseInProcessIssue(t *testing.T) {
	f := newFake()
	f.add(7, "guettli", "open", "loop/code-in-process", config.CIFailureLabel)
	f.issues[7].Title = "CI workflow failed: build"
	f.workflowRuns = []tracker.WorkflowRun{
		{WorkflowName: "build", RunID: 9, RunAttempt: 1, Conclusion: "success", HTMLURL: "https://example.test/runs/9", HeadBranch: "main", Event: "push"},
	}
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{planPrompt(), codePrompt()}
	r.stats = newTickStats()

	if err := r.checkCIWorkflows(context.Background()); err != nil {
		t.Fatalf("checkCIWorkflows: %v", err)
	}
	if len(f.closed) != 0 {
		t.Fatalf("closed = %v, want [] (mid-run issue must stay open)", f.closed)
	}
	if r.stats.ciWorkflowIssuesClosed != 0 {
		t.Fatalf("ciWorkflowIssuesClosed = %d, want 0", r.stats.ciWorkflowIssuesClosed)
	}
	if len(f.comments[7]) != 0 {
		t.Fatalf("mid-run issue must not receive a closing comment, got %v", f.comments[7])
	}
}

// TestCheckCIWorkflowsFailureRecoveryRefailReopens exercises the full cycle:
// a reproduced failure files an issue, a green run closes it, and a later
// failure files a fresh issue rather than being suppressed by the closed one.
// This is the dedup acceptance criterion — the close must not leave a
// tombstone that silences a genuine re-break.
func TestCheckCIWorkflowsFailureRecoveryRefailReopens(t *testing.T) {
	f := newFake()
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{planPrompt(), codePrompt()}
	r.stats = newTickStats()

	// Tick 1: reproduced failure files the tracking issue.
	f.workflowRuns = []tracker.WorkflowRun{
		{WorkflowName: "build", RunID: 1, RunAttempt: 2, Conclusion: "failure", HTMLURL: "https://example.test/runs/1"},
	}
	if err := r.checkCIWorkflows(context.Background()); err != nil {
		t.Fatalf("tick 1: %v", err)
	}
	if r.stats.ciWorkflowIssuesCreated != 1 {
		t.Fatalf("tick 1: ciWorkflowIssuesCreated = %d, want 1", r.stats.ciWorkflowIssuesCreated)
	}
	first := 1000 // first CreateIssue number from the fake
	if f.issues[first] == nil || f.issues[first].State != "open" {
		t.Fatalf("tick 1: expected open issue #%d, got %v", first, issueNumbers(f))
	}

	// Tick 2: the workflow recovers on the default branch; the tracking issue
	// is closed.
	f.workflowRuns = []tracker.WorkflowRun{
		{WorkflowName: "build", RunID: 2, RunAttempt: 1, Conclusion: "success", HTMLURL: "https://example.test/runs/2", HeadBranch: "main", Event: "push"},
	}
	if err := r.checkCIWorkflows(context.Background()); err != nil {
		t.Fatalf("tick 2: %v", err)
	}
	if r.stats.ciWorkflowIssuesClosed != 1 {
		t.Fatalf("tick 2: ciWorkflowIssuesClosed = %d, want 1", r.stats.ciWorkflowIssuesClosed)
	}
	if f.issues[first].State != "closed" {
		t.Fatalf("tick 2: issue #%d state = %q, want closed", first, f.issues[first].State)
	}

	// Tick 3: the workflow breaks again; a fresh issue is filed, not
	// suppressed by the closed one.
	f.workflowRuns = []tracker.WorkflowRun{
		{WorkflowName: "build", RunID: 3, RunAttempt: 2, Conclusion: "failure", HTMLURL: "https://example.test/runs/3"},
	}
	if err := r.checkCIWorkflows(context.Background()); err != nil {
		t.Fatalf("tick 3: %v", err)
	}
	if r.stats.ciWorkflowIssuesCreated != 2 {
		t.Fatalf("tick 3: ciWorkflowIssuesCreated = %d, want 2 (closed issue must not dedup)", r.stats.ciWorkflowIssuesCreated)
	}
	if f.issues[first+1] == nil || f.issues[first+1].State != "open" {
		t.Fatalf("tick 3: expected a fresh open issue #%d, got %v", first+1, issueNumbers(f))
	}
}

// TestCheckCIWorkflowsRecoveryRequiresDefaultBranchRun pins the branch/event
// gate on the recovery close (issue #1490). ListWorkflowRuns reduces the
// Actions listing to "most recent run per workflow" across *all* branches, so
// the green run the loop sees is routinely a fix branch's own pull_request run
// — which says nothing about whether the default branch recovered. Only a run
// the repository itself triggered on the default branch (including a
// merge-queue run on its temporary branch) may close the tracking issue.
func TestCheckCIWorkflowsRecoveryRequiresDefaultBranchRun(t *testing.T) {
	for _, tc := range []struct {
		name       string
		headBranch string
		event      string
		wantClosed bool
	}{
		{"push-on-default", "main", "push", true},
		{"schedule-on-default", "main", "schedule", true},
		{"manual-rerun-on-default", "main", "workflow_dispatch", true},
		{"merge-queue", "gh-readonly-queue/main/pr-798-abc123", "merge_group", true},
		{"pull-request-on-fix-branch", "issue-797-galaxy-fallback", "pull_request", false},
		{"push-on-other-branch", "release", "push", false},
		{"merge-queue-branch-wrong-event", "gh-readonly-queue/main/pr-798-abc123", "pull_request", false},
		{"unknown", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake()
			f.add(7, "guettli", "open", config.CIFailureLabel)
			f.issues[7].Title = "CI workflow failed: build"
			f.workflowRuns = []tracker.WorkflowRun{{
				WorkflowName: "build", RunID: 9, RunAttempt: 1, Conclusion: "success",
				HTMLURL:    "https://example.test/runs/9",
				HeadBranch: tc.headBranch,
				Event:      tc.event,
			}}
			r := newRunner(t, f, "")
			r.Repo.Prompts = []*config.Prompt{planPrompt(), codePrompt()}
			r.stats = newTickStats()

			if err := r.checkCIWorkflows(context.Background()); err != nil {
				t.Fatalf("checkCIWorkflows: %v", err)
			}
			if gotClosed := len(f.closed) == 1 && f.closed[0] == 7; gotClosed != tc.wantClosed {
				t.Fatalf("closed = %v, want issue 7 closed = %v", f.closed, tc.wantClosed)
			}
			want := 0
			if tc.wantClosed {
				want = 1
			}
			if r.stats.ciWorkflowIssuesClosed != want {
				t.Fatalf("ciWorkflowIssuesClosed = %d, want %d", r.stats.ciWorkflowIssuesClosed, want)
			}
		})
	}
}

// TestCheckCIWorkflowsLeavesIssueOpenWhileFixPROpen covers the second #1490
// guard: even a genuine green run on the default branch must not close a
// ci-failure issue whose loop-opened fix PR is still open. The PR's "Closes #N"
// will close the issue when it merges; closing early makes the PR an orphan in
// the eyes of reconcileCodePRs, which then throws the fix away.
func TestCheckCIWorkflowsLeavesIssueOpenWhileFixPROpen(t *testing.T) {
	f := newFake()
	f.add(797, "guettli", "open", config.CIFailureLabel)
	f.issues[797].Title = "CI workflow failed: ci"
	seedCodePR(f, 797, "galaxy-fallback")
	f.workflowRuns = []tracker.WorkflowRun{
		{WorkflowName: "ci", RunID: 9, RunAttempt: 1, Conclusion: "success", HTMLURL: "https://example.test/runs/9", HeadBranch: "main", Event: "push"},
	}
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{planPrompt(), codePrompt()}
	r.stats = newTickStats()

	if err := r.checkCIWorkflows(context.Background()); err != nil {
		t.Fatalf("checkCIWorkflows: %v", err)
	}
	if len(f.closed) != 0 {
		t.Fatalf("closed = %v, want [] (an open fix PR must keep the issue open)", f.closed)
	}
	if r.stats.ciWorkflowIssuesClosed != 0 {
		t.Fatalf("ciWorkflowIssuesClosed = %d, want 0", r.stats.ciWorkflowIssuesClosed)
	}
	// The skip repeats on every tick for as long as the PR is open, so it must
	// stay quiet.
	if len(f.comments[797]) != 0 {
		t.Fatalf("issue must not be commented on, got %v", f.comments[797])
	}
}

// TestCheckCIWorkflowsClosesWhenFixPRIsNotLoopOwned verifies the fix-PR guard
// uses the same ownership signal as the reaper (#1071): a PR sitting on an
// "issue-<N>-*" branch without the agentloop:issue-link block is not the loop's
// fix PR, so it does not hold the close back — and the reaper would not have
// reaped it either.
func TestCheckCIWorkflowsClosesWhenFixPRIsNotLoopOwned(t *testing.T) {
	f := newFake()
	f.add(797, "guettli", "open", config.CIFailureLabel)
	f.issues[797].Title = "CI workflow failed: ci"
	num := f.nextPRNumber
	f.nextPRNumber++
	f.prsByNumber[num] = &fakePR{
		Number: num,
		Head:   "issue-797-galaxy-fallback",
		Base:   "main",
		Body:   "A hand-opened PR with no managed issue-link block.",
	}
	f.workflowRuns = []tracker.WorkflowRun{
		{WorkflowName: "ci", RunID: 9, RunAttempt: 1, Conclusion: "success", HTMLURL: "https://example.test/runs/9", HeadBranch: "main", Event: "push"},
	}
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{planPrompt(), codePrompt()}
	r.stats = newTickStats()

	if err := r.checkCIWorkflows(context.Background()); err != nil {
		t.Fatalf("checkCIWorkflows: %v", err)
	}
	if len(f.closed) != 1 || f.closed[0] != 797 {
		t.Fatalf("closed = %v, want [797]", f.closed)
	}
}

// TestCheckCIWorkflowsLeavesIssueOpenWhenFixPRLookupFails verifies the
// conservative error path: when the fix-PR lookup cannot be made, the issue
// stays open and the tick does not fail. A transient forge error must never be
// the thing that strands a correct fix — the next tick retries.
func TestCheckCIWorkflowsLeavesIssueOpenWhenFixPRLookupFails(t *testing.T) {
	f := newFake()
	f.add(797, "guettli", "open", config.CIFailureLabel)
	f.issues[797].Title = "CI workflow failed: ci"
	f.listOpenPRsErr = errors.New("forge unavailable")
	f.workflowRuns = []tracker.WorkflowRun{
		{WorkflowName: "ci", RunID: 9, RunAttempt: 1, Conclusion: "success", HTMLURL: "https://example.test/runs/9", HeadBranch: "main", Event: "push"},
	}
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{planPrompt(), codePrompt()}
	r.stats = newTickStats()

	if err := r.checkCIWorkflows(context.Background()); err != nil {
		t.Fatalf("checkCIWorkflows: %v", err)
	}
	if len(f.closed) != 0 {
		t.Fatalf("closed = %v, want [] (a failed lookup must not close the issue)", f.closed)
	}
	if r.stats.ciWorkflowIssuesClosed != 0 {
		t.Fatalf("ciWorkflowIssuesClosed = %d, want 0", r.stats.ciWorkflowIssuesClosed)
	}
}

// TestCIFailureFixPRSurvivesItsOwnGreenRun is the regression test for the exact
// sequence from issue #1490, which played out three times in a row on
// guettli/gitops: a ci-failure issue gets a fix PR, the fix branch's own
// pull_request run goes green, the loop reads that as "CI recovered" and closes
// the issue, and reconcileCodePRs then closes the fix PR as an orphan — three
// minutes after it opened, green on every check. One tick must leave both the
// issue and the PR open.
func TestCIFailureFixPRSurvivesItsOwnGreenRun(t *testing.T) {
	f := newFake()
	f.add(797, "guettli", "open", "loop/code-ci-pending", config.CIFailureLabel)
	f.issues[797].Title = "CI workflow failed: ci"
	prNum := seedCodePR(f, 797, "galaxy-fallback")
	f.workflowRuns = []tracker.WorkflowRun{{
		WorkflowName: "ci", RunID: 40091931699, RunAttempt: 1, Conclusion: "success",
		HTMLURL:    "https://example.test/runs/40091931699",
		HeadBranch: "issue-797-galaxy-fallback",
		Event:      "pull_request",
		PRNumber:   prNum,
	}}
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{planPrompt(), codePrompt()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if f.issues[797].State != "open" {
		t.Fatalf("issue 797 state = %q, want open (a fix branch's own green run is not a recovery)", f.issues[797].State)
	}
	if len(f.closedPRs) != 0 {
		t.Fatalf("fix PR must stay open, closedPRs = %v", f.closedPRs)
	}
	if len(f.deletedBranches) != 0 {
		t.Fatalf("fix PR's branch must not be deleted, deletedBranches = %v", f.deletedBranches)
	}
}

// issueNumbers extracts the numbers of every issue currently in the fake,
// for human-readable test diagnostics.
func issueNumbers(f *fakeTracker) []int {
	out := make([]int, 0, len(f.issues))
	for n := range f.issues {
		out = append(out, n)
	}
	return out
}
