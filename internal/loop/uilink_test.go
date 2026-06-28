package loop

import (
	"context"
	"strings"
	"testing"
)

// TestRenderUILinkSection asserts the formatted markdown matches the
// hash-routed deep-link contract described in issue #454.
func TestRenderUILinkSection(t *testing.T) {
	got := renderUILinkSection("repo-name", 42)
	want := "[Open in AgentLoop UI](https://agentloop.thomas-guettler.de/#/issues/repo-name/42)"
	if got != want {
		t.Errorf("renderUILinkSection = %q, want %q", got, want)
	}
}

// TestSyncCodePRIssueLinkForcesUILinkToTop guards the issue #538 contract on
// PRs: the reconciler must move the agentloop:ui-link block to the very top
// even when the PR body already carries the block below the issue-link block.
// This is the asymmetric companion to
// TestSyncIssueUILinkMovesUILinkAboveExistingManagedBlocks — the same rule
// applies to code PR descriptions, so a developer reading the PR finds the
// link in the first paragraph.
func TestSyncCodePRIssueLinkForcesUILinkToTop(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code")
	num := f.nextPRNumber
	f.nextPRNumber++
	uiOpen, uiClose := uiLinkTags()
	issueOpen, issueClose := issueLinkTags()
	// Body shape with the UI link installed below the issue-link block: the
	// reconciler must re-anchor it to the very top of the PR description.
	f.prsByNumber[num] = &fakePR{
		Number: num,
		Head:   "issue-1-foo",
		Body: issueOpen + "\nCloses #1 — T\n" + issueClose + "\n\n" +
			uiOpen + "\n[Open in AgentLoop UI](https://agentloop.thomas-guettler.de/#/issues/r/1)\n" + uiClose + "\n\n" +
			"agent's original PR body",
	}

	r := newRunner(t, f, "")
	issue := *f.issues[1]

	if err := r.syncCodePRIssueLink(context.Background(), issue, num); err != nil {
		t.Fatalf("syncCodePRIssueLink: %v", err)
	}

	body := f.prsByNumber[num].Body
	if !strings.HasPrefix(body, uiOpen) {
		t.Errorf("PR body should start with the UI-link block, got %q", body)
	}
	if strings.Count(body, uiOpen) != 1 {
		t.Errorf("expected exactly one UI-link open tag, got %d in %q",
			strings.Count(body, uiOpen), body)
	}
	if strings.Index(body, uiOpen) >= strings.Index(body, issueOpen) {
		t.Errorf("UI link must appear before the issue-link block, got %q", body)
	}
	if !strings.Contains(body, "agent's original PR body") {
		t.Errorf("agent's body should be preserved, got %q", body)
	}
}

// TestSyncCodePRIssueLinkPrependsUILink: a PR body with no managed sections
// must come out with the agentloop:ui-link block at the very top, above the
// agentloop:issue-link block, with both pointing at the originating issue.
func TestSyncCodePRIssueLinkPrependsUILink(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code")
	num := f.nextPRNumber
	f.nextPRNumber++
	f.prsByNumber[num] = &fakePR{
		Number: num,
		Head:   "issue-1-foo",
		Body:   "agent's original PR body",
	}

	r := newRunner(t, f, "")
	issue := *f.issues[1]

	if err := r.syncCodePRIssueLink(context.Background(), issue, num); err != nil {
		t.Fatalf("syncCodePRIssueLink: %v", err)
	}

	body := f.prsByNumber[num].Body
	uiOpen, uiClose := uiLinkTags()
	if !strings.HasPrefix(body, uiOpen) {
		t.Errorf("body should start with %q, got %q", uiOpen, body)
	}
	want := "[Open in AgentLoop UI](https://agentloop.thomas-guettler.de/#/issues/r/1)"
	if !strings.Contains(body, want) {
		t.Errorf("body should contain %q, got %q", want, body)
	}
	if !strings.Contains(body, uiClose) {
		t.Errorf("body should contain the UI-link close tag, got %q", body)
	}
}

// TestSyncIssueUILinkPrependsUILink: refreshing the managed blocks on an
// issue must prepend the AgentLoop UI link at the top of the issue body so a
// developer reading the issue in the forge can jump straight to the agent's
// per-issue view.
func TestSyncIssueUILinkPrependsUILink(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan")
	f.issues[1].Body = "Original issue body text."

	r := newRunner(t, f, "")

	ctx := context.Background()
	issue, err := f.GetIssue(ctx, 1)
	if err != nil {
		t.Fatalf("GetIssue: %v", err)
	}

	if err := r.syncIssueUILink(ctx, issue); err != nil {
		t.Fatalf("syncIssueUILink: %v", err)
	}

	updated, err := f.GetIssue(ctx, 1)
	if err != nil {
		t.Fatalf("GetIssue: %v", err)
	}

	uiOpen, uiClose := uiLinkTags()
	if !strings.HasPrefix(updated.Body, uiOpen) {
		t.Errorf("issue body should start with the UI-link block, got %q", updated.Body)
	}
	want := "[Open in AgentLoop UI](https://agentloop.thomas-guettler.de/#/issues/r/1)"
	if !strings.Contains(updated.Body, want) {
		t.Errorf("issue body should contain %q, got %q", want, updated.Body)
	}
	if !strings.Contains(updated.Body, uiClose) {
		t.Errorf("issue body should contain the UI-link close tag, got %q", updated.Body)
	}
	if !strings.Contains(updated.Body, "Original issue body text.") {
		t.Errorf("original body should be preserved, got %q", updated.Body)
	}
}

// TestSyncIssueUILinkMovesUILinkAboveExistingManagedBlocks guards the
// contract spelled out in issue #538: the AgentLoop UI link must sit at the
// very top of the issue body, even when another managed block (the plan
// section is the common case) was prepended above an already-installed UI
// link block. publishPlanPR prepends the plan section to fresh.Body without
// re-locating the UI link, which would otherwise be left below the plan
// after this reconciler runs — prependManagedSection preserves the existing
// block's position. syncIssueUILink therefore re-anchors the UI link to the
// top so a developer reading the forge issue still finds the deep link in
// the first paragraph.
func TestSyncIssueUILinkMovesUILinkAboveExistingManagedBlocks(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan")

	uiOpen, uiClose := uiLinkTags()
	planOpen := "<!-- " + planSectionMarker("plan") + " -->"
	planClose := "<!-- /" + planSectionMarker("plan") + " -->"
	// Body shape produced when publishPlanPR runs against a body whose UI
	// link was installed by a previous tick: the plan block has been
	// prepended above the UI link.
	f.issues[1].Body = planOpen + "\nplan body\n" + planClose + "\n\n" +
		uiOpen + "\n[Open in AgentLoop UI](https://agentloop.thomas-guettler.de/#/issues/r/1)\n" + uiClose + "\n\n" +
		"Original issue body text."

	r := newRunner(t, f, "")

	ctx := context.Background()
	issue, err := f.GetIssue(ctx, 1)
	if err != nil {
		t.Fatalf("GetIssue: %v", err)
	}
	if err := r.syncIssueUILink(ctx, issue); err != nil {
		t.Fatalf("syncIssueUILink: %v", err)
	}

	updated, err := f.GetIssue(ctx, 1)
	if err != nil {
		t.Fatalf("GetIssue: %v", err)
	}
	if !strings.HasPrefix(updated.Body, uiOpen) {
		t.Errorf("issue body should start with the UI-link block, got %q", updated.Body)
	}
	if strings.Count(updated.Body, uiOpen) != 1 {
		t.Errorf("expected exactly one UI-link open tag, got %d in %q",
			strings.Count(updated.Body, uiOpen), updated.Body)
	}
	if strings.Index(updated.Body, uiOpen) >= strings.Index(updated.Body, planOpen) {
		t.Errorf("UI link must appear before the plan block, got %q", updated.Body)
	}
	if !strings.Contains(updated.Body, "Original issue body text.") {
		t.Errorf("original body should be preserved, got %q", updated.Body)
	}
}
