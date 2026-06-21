package loop

import (
	"context"
	"strings"
	"testing"

	forges "github.com/git-pkgs/forge"
)

func issueLinkTags() (string, string) {
	return "<!-- " + issueLinkMarker + " -->", "<!-- /" + issueLinkMarker + " -->"
}

func uiLinkTags() (string, string) {
	return "<!-- " + uiLinkMarker + " -->", "<!-- /" + uiLinkMarker + " -->"
}

// TestRenderIssueLinkSectionWithTitle verifies the rendered section embeds
// the issue number and title in the "Closes #N — Title" form so the link is
// visible at a glance and forges that honour "Closes #N" auto-close the
// issue on merge.
func TestRenderIssueLinkSectionWithTitle(t *testing.T) {
	got := renderIssueLinkSection(forges.Issue{Number: 321, Title: "Link from PR description to issue"})
	want := "Closes #321 — Link from PR description to issue"
	if got != want {
		t.Errorf("renderIssueLinkSection = %q, want %q", got, want)
	}
}

// TestRenderIssueLinkSectionNoTitle drops the em-dash when the title is
// empty so the section is not rendered as "Closes #N — ".
func TestRenderIssueLinkSectionNoTitle(t *testing.T) {
	got := renderIssueLinkSection(forges.Issue{Number: 321})
	want := "Closes #321"
	if got != want {
		t.Errorf("renderIssueLinkSection(no title) = %q, want %q", got, want)
	}
}

// TestSyncCodePRIssueLinkInsertsAtTop: the first tick on a PR whose body
// has no managed section must prepend the block at the top, leaving the
// agent-authored body intact below the section.
func TestSyncCodePRIssueLinkInsertsAtTop(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code")
	num := f.nextPRNumber
	f.nextPRNumber++
	f.prsByNumber[num] = &fakePR{
		Number:  num,
		Head:    "issue-1-foo",
		Body:    "agent's original PR body",
		HTMLURL: "http://pr/issue-1-foo",
	}

	r := newRunner(t, f, "")
	issue := *f.issues[1]

	if err := r.syncCodePRIssueLink(context.Background(), issue, num); err != nil {
		t.Fatalf("syncCodePRIssueLink: %v", err)
	}

	body := f.prsByNumber[num].Body
	open, closeTag := issueLinkTags()
	uiOpen, _ := uiLinkTags()
	if !strings.HasPrefix(body, uiOpen) {
		t.Errorf("body should start with %q (UI link above issue-link), got %q", uiOpen, body)
	}
	if !strings.Contains(body, open) {
		t.Errorf("body should contain the issue-link open tag %q, got %q", open, body)
	}
	if strings.Index(body, uiOpen) >= strings.Index(body, open) {
		t.Errorf("UI link must appear before the issue-link block, got %q", body)
	}
	if !strings.Contains(body, "Closes #1 — T") {
		t.Errorf("body should contain the rendered link, got %q", body)
	}
	if !strings.Contains(body, closeTag) {
		t.Errorf("body should contain the close tag, got %q", body)
	}
	if !strings.Contains(body, "agent's original PR body") {
		t.Errorf("agent's body should be preserved below the section, got %q", body)
	}
	if f.prBodyUpdates[num] != 1 {
		t.Errorf("UpdatePRBody call count = %d, want 1", f.prBodyUpdates[num])
	}
}

// TestSyncCodePRIssueLinkNoopWhenUpToDate: a second tick on a body that
// already carries the up-to-date block must not rewrite the PR. The
// reconciler reads the body, computes the desired body, and short-circuits
// on byte equality — proving the "update only if changed" guarantee.
func TestSyncCodePRIssueLinkNoopWhenUpToDate(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code")
	num := f.nextPRNumber
	f.nextPRNumber++
	f.prsByNumber[num] = &fakePR{
		Number: num,
		Head:   "issue-1-foo",
		Body:   "agent's body",
	}

	r := newRunner(t, f, "")
	issue := *f.issues[1]

	// First call seeds the section.
	if err := r.syncCodePRIssueLink(context.Background(), issue, num); err != nil {
		t.Fatalf("syncCodePRIssueLink #1: %v", err)
	}
	if f.prBodyUpdates[num] != 1 {
		t.Fatalf("after first call, UpdatePRBody count = %d, want 1", f.prBodyUpdates[num])
	}
	bodyAfterFirst := f.prsByNumber[num].Body

	// Second call: nothing changed, so no write.
	if err := r.syncCodePRIssueLink(context.Background(), issue, num); err != nil {
		t.Fatalf("syncCodePRIssueLink #2: %v", err)
	}
	if f.prBodyUpdates[num] != 1 {
		t.Errorf("after second call, UpdatePRBody count = %d, want 1 (no churn)", f.prBodyUpdates[num])
	}
	if f.prsByNumber[num].Body != bodyAfterFirst {
		t.Errorf("body was rewritten on no-op tick: %q vs %q", f.prsByNumber[num].Body, bodyAfterFirst)
	}
}

// TestSyncCodePRIssueLinkUpdatesOnTitleDrift: the issue title changed
// between ticks. The reconciler must rewrite the managed block to match
// the new title while leaving the agent-authored body below the section
// untouched.
func TestSyncCodePRIssueLinkUpdatesOnTitleDrift(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code")
	num := f.nextPRNumber
	f.nextPRNumber++
	f.prsByNumber[num] = &fakePR{
		Number: num,
		Head:   "issue-1-foo",
		Body:   "agent's body",
	}

	r := newRunner(t, f, "")
	issue := *f.issues[1]
	if err := r.syncCodePRIssueLink(context.Background(), issue, num); err != nil {
		t.Fatalf("syncCodePRIssueLink #1: %v", err)
	}

	// Simulate an upstream title change.
	f.issues[1].Title = "Renamed: link from PR description to issue"
	updated := *f.issues[1]
	if err := r.syncCodePRIssueLink(context.Background(), updated, num); err != nil {
		t.Fatalf("syncCodePRIssueLink #2: %v", err)
	}

	if f.prBodyUpdates[num] != 2 {
		t.Errorf("UpdatePRBody count = %d, want 2 (insert + update)", f.prBodyUpdates[num])
	}
	body := f.prsByNumber[num].Body
	if !strings.Contains(body, "Closes #1 — Renamed: link from PR description to issue") {
		t.Errorf("body should reflect the new title, got %q", body)
	}
	if !strings.Contains(body, "agent's body") {
		t.Errorf("agent's body should be preserved across updates, got %q", body)
	}
}

// TestSyncCodePRIssueLinkPreservesUserMovedBlock: a maintainer who moves the
// managed block to a different position in the body (e.g. underneath their
// own intro paragraph) expects the reconciler to refresh the block IN
// PLACE rather than re-prepending a second copy at the top.
func TestSyncCodePRIssueLinkPreservesUserMovedBlock(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code")
	num := f.nextPRNumber
	f.nextPRNumber++
	open, closeTag := issueLinkTags()
	movedBody := "## Intro\n\nSome PR notes from the maintainer.\n\n" +
		open + "\nCloses #1 — Old title\n" + closeTag + "\n"
	f.prsByNumber[num] = &fakePR{
		Number: num,
		Head:   "issue-1-foo",
		Body:   movedBody,
	}

	r := newRunner(t, f, "")
	issue := *f.issues[1] // Title is "T"

	if err := r.syncCodePRIssueLink(context.Background(), issue, num); err != nil {
		t.Fatalf("syncCodePRIssueLink: %v", err)
	}

	body := f.prsByNumber[num].Body
	if strings.HasPrefix(body, open) {
		t.Errorf("block was re-prepended despite user having moved it; body = %q", body)
	}
	if strings.Count(body, open) != 1 {
		t.Errorf("expected exactly one open marker, got %d in %q", strings.Count(body, open), body)
	}
	if !strings.Contains(body, "## Intro") {
		t.Errorf("maintainer's intro should be preserved, got %q", body)
	}
	if !strings.Contains(body, "Closes #1 — T") {
		t.Errorf("block content should be refreshed to current title, got %q", body)
	}
}

// TestSyncCodePRIssueLinkZeroPRNumberIsNoop: callers may pass prNumber=0
// when no PR has been discovered yet for an issue. The reconciler must
// silently no-op rather than hitting the tracker.
func TestSyncCodePRIssueLinkZeroPRNumberIsNoop(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code")
	r := newRunner(t, f, "")

	if err := r.syncCodePRIssueLink(context.Background(), *f.issues[1], 0); err != nil {
		t.Fatalf("syncCodePRIssueLink(0): %v", err)
	}
	if len(f.prBodyUpdates) != 0 {
		t.Errorf("UpdatePRBody must not be called for prNumber=0, got %v", f.prBodyUpdates)
	}
}
