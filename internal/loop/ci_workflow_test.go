package loop

import (
	"context"
	"strings"
	"testing"

	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/lock"
	"github.com/guettli/agentloop/internal/tracker"
)

// TestCheckCIWorkflowsOpensIssueOnFailure verifies that a failing workflow
// run causes checkCIWorkflows to open a new issue carrying both the code
// prompt's InputLabel (so the agent picks it up) and the CIFailureLabel
// dedup marker.
func TestCheckCIWorkflowsOpensIssueOnFailure(t *testing.T) {
	f := newFake()
	f.workflowRuns = []tracker.WorkflowRun{
		{WorkflowName: "build", RunID: 1, Conclusion: "failure", HTMLURL: "https://example.test/runs/1"},
	}
	r := newRunner(t, f, "")
	r.Loop.Prompts = []*config.Prompt{planPrompt(), codePrompt()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if r.stats.ciWorkflowIssuesCreated != 1 {
		t.Fatalf("ciWorkflowIssuesCreated = %d, want 1", r.stats.ciWorkflowIssuesCreated)
	}
	// Find the issue created by checkCIWorkflows (nextIssueNumber starts at 1000).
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
	// The dedup marker label must have been ensured.
	if !f.ensured[config.CIFailureLabel] {
		t.Fatalf("ensureLabels did not register %q", config.CIFailureLabel)
	}
}

// TestCheckCIWorkflowsDedupesAgainstOpenIssue verifies that a second
// failing tick for the same workflow does NOT open a duplicate issue while
// the first one is still open. By the time the dedup query runs on a later
// tick the issue's loop/code label has typically already been promoted to
// loop/code-in-process by start(), so the fixture mirrors that with a live
// lock; the marker label (and not the loop/* state) is what carries dedup.
func TestCheckCIWorkflowsDedupesAgainstOpenIssue(t *testing.T) {
	f := newFake()
	f.add(7, "guettli", "open", "loop/code-in-process", config.CIFailureLabel)
	f.issues[7].Title = "CI workflow failed: build"
	f.workflowRuns = []tracker.WorkflowRun{
		{WorkflowName: "build", RunID: 9, Conclusion: "failure", HTMLURL: "https://example.test/runs/9"},
	}
	r := newRunner(t, f, "")
	r.Loop.Prompts = []*config.Prompt{planPrompt(), codePrompt()}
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
// workflows on the repository failed.
func TestCheckCIWorkflowsSkipsNonFailingRuns(t *testing.T) {
	f := newFake()
	f.workflowRuns = []tracker.WorkflowRun{
		{WorkflowName: "build", RunID: 1, Conclusion: "success", HTMLURL: "https://example.test/runs/1"},
		{WorkflowName: "test", RunID: 2, Conclusion: "failure", HTMLURL: "https://example.test/runs/2"},
		{WorkflowName: "lint", RunID: 3, Conclusion: "cancelled", HTMLURL: "https://example.test/runs/3"},
		{WorkflowName: "deploy", RunID: 4, Conclusion: "", HTMLURL: "https://example.test/runs/4"}, // in-progress
	}
	r := newRunner(t, f, "")
	r.Loop.Prompts = []*config.Prompt{planPrompt(), codePrompt()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if r.stats.ciWorkflowIssuesCreated != 1 {
		t.Fatalf("ciWorkflowIssuesCreated = %d, want 1 (only \"test\" failed)", r.stats.ciWorkflowIssuesCreated)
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
		{WorkflowName: "build", RunID: 1, Conclusion: "failure"},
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
// without actually fixing CI), a new failing tick opens a fresh issue.
// Without this, a workflow that broke again after a misguided close would
// silently stop being reported.
func TestCheckCIWorkflowsClosedDuplicateDoesNotDedup(t *testing.T) {
	f := newFake()
	f.add(7, "guettli", "closed", config.CIFailureLabel)
	f.issues[7].Title = "CI workflow failed: build"
	f.workflowRuns = []tracker.WorkflowRun{
		{WorkflowName: "build", RunID: 9, Conclusion: "failure"},
	}
	r := newRunner(t, f, "")
	r.Loop.Prompts = []*config.Prompt{planPrompt(), codePrompt()}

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
	r.Loop.Prompts = []*config.Prompt{planPrompt(), codePrompt()}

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

// issueNumbers extracts the numbers of every issue currently in the fake,
// for human-readable test diagnostics.
func issueNumbers(f *fakeTracker) []int {
	out := make([]int, 0, len(f.issues))
	for n := range f.issues {
		out = append(out, n)
	}
	return out
}
