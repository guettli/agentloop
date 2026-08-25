package loop

import (
	"context"
	"strings"
	"testing"
)

func TestPRWarningAddedWhenLoopLabelPresent(t *testing.T) {
	f := newFake()
	r := newRunner(t, f, "")

	prNum := seedCodePR(f, 1, "test-feature", "loop/plan", "enhancement")
	f.prsByNumber[prNum].Body = "Initial PR description."

	if err := r.reconcilePRLoopWarnings(context.Background()); err != nil {
		t.Fatalf("reconcilePRLoopWarnings: %v", err)
	}

	body := f.prsByNumber[prNum].Body
	if !strings.HasPrefix(body, "<!-- "+prLoopWarningMarker+" -->") {
		t.Errorf("PR body must start with warning marker, got:\n%s", body)
	}
	if !strings.Contains(body, "AgentLoop only works on issues, not on pull requests.") {
		t.Errorf("PR body must contain warning text, got:\n%s", body)
	}
	if !strings.Contains(body, "Initial PR description.") {
		t.Errorf("PR body must retain initial description, got:\n%s", body)
	}
}

func TestPRWarningIdempotent(t *testing.T) {
	f := newFake()
	r := newRunner(t, f, "")

	prNum := seedCodePR(f, 1, "test-feature", "loop/code")
	f.prsByNumber[prNum].Body = "Initial PR description."

	if err := r.reconcilePRLoopWarnings(context.Background()); err != nil {
		t.Fatalf("first reconcile: %v", err)
	}
	bodyAfterFirst := f.prsByNumber[prNum].Body

	if err := r.reconcilePRLoopWarnings(context.Background()); err != nil {
		t.Fatalf("second reconcile: %v", err)
	}
	if f.prsByNumber[prNum].Body != bodyAfterFirst {
		t.Errorf("body modified on second tick: got %q, want %q", f.prsByNumber[prNum].Body, bodyAfterFirst)
	}
}

func TestPRWarningStrippedWhenLoopLabelRemoved(t *testing.T) {
	f := newFake()
	r := newRunner(t, f, "")

	prNum := seedCodePR(f, 1, "test-feature", "loop/code")
	origBody := "Original PR description."
	f.prsByNumber[prNum].Body = origBody

	if err := r.reconcilePRLoopWarnings(context.Background()); err != nil {
		t.Fatalf("first reconcile: %v", err)
	}
	if !strings.Contains(f.prsByNumber[prNum].Body, prLoopWarningMarker) {
		t.Fatal("expected warning marker present")
	}

	// User removes loop/code label
	f.prsByNumber[prNum].Labels = []string{"enhancement"}

	if err := r.reconcilePRLoopWarnings(context.Background()); err != nil {
		t.Fatalf("second reconcile after label removal: %v", err)
	}
	body := f.prsByNumber[prNum].Body
	if strings.Contains(body, prLoopWarningMarker) {
		t.Errorf("warning marker must be stripped when loop/ label is removed, got:\n%s", body)
	}
	if strings.TrimSpace(body) != origBody {
		t.Errorf("body after stripping warning = %q, want %q", strings.TrimSpace(body), origBody)
	}
}

func TestPRWarningNonLoopPRUntouched(t *testing.T) {
	f := newFake()
	r := newRunner(t, f, "")

	prNum := seedCodePR(f, 1, "test-feature", "automerge", "dependencies")
	origBody := "Plain PR description."
	f.prsByNumber[prNum].Body = origBody

	if err := r.reconcilePRLoopWarnings(context.Background()); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if f.prsByNumber[prNum].Body != origBody {
		t.Errorf("body changed without loop labels: got %q, want %q", f.prsByNumber[prNum].Body, origBody)
	}
}

func TestPRWarningPreservesUILinkAndIssueLink(t *testing.T) {
	f := newFake()
	r := newRunner(t, f, "")

	prNum := seedCodePR(f, 42, "test-feature", "loop/plan")
	// Pre-populate with UI link and issue link
	initialBody := "<!-- agentloop:ui-link -->\n[Open in AgentLoop UI](http://ui)\n<!-- /agentloop:ui-link -->\n\n<!-- agentloop:issue-link -->\nCloses #42 — Title\n<!-- /agentloop:issue-link -->\n\nPR body"
	f.prsByNumber[prNum].Body = initialBody

	if err := r.reconcilePRLoopWarnings(context.Background()); err != nil {
		t.Fatalf("reconcile with loop/plan: %v", err)
	}

	body := f.prsByNumber[prNum].Body
	if !strings.HasPrefix(body, "<!-- "+prLoopWarningMarker+" -->") {
		t.Fatalf("warning must be at top of body, got:\n%s", body)
	}
	if !strings.Contains(body, "agentloop:ui-link") || !strings.Contains(body, "agentloop:issue-link") {
		t.Errorf("UI link and issue link must be preserved, got:\n%s", body)
	}

	// Remove loop/plan
	f.prsByNumber[prNum].Labels = nil
	if err := r.reconcilePRLoopWarnings(context.Background()); err != nil {
		t.Fatalf("reconcile after label removal: %v", err)
	}
	cleanedBody := f.prsByNumber[prNum].Body
	if strings.Contains(cleanedBody, prLoopWarningMarker) {
		t.Errorf("warning must be gone, got:\n%s", cleanedBody)
	}
	if !strings.Contains(cleanedBody, "agentloop:ui-link") || !strings.Contains(cleanedBody, "agentloop:issue-link") {
		t.Errorf("UI link and issue link must still be preserved, got:\n%s", cleanedBody)
	}
}
