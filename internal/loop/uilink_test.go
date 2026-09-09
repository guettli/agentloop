package loop

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/config"
)

// TestRenderUILinkSection asserts the formatted markdown matches the
// History-API deep-link contract (issue #601): the SPA is history-routed
// (/issues/{loop}/{number}), no leading `#/`.
func TestRenderUILinkSection(t *testing.T) {
	got := renderUILinkSection("repo-name", 42)
	want := "[Open in AgentLoop UI](https://agentloop.thomas-guettler.de/issues/repo-name/42)"
	if got != want {
		t.Errorf("renderUILinkSection = %q, want %q", got, want)
	}
}

// TestRenderRunUILink asserts the per-run deep-link format (issues #587, #601):
// /issues/{loop}/{number}/runs/{run}.
func TestRenderRunUILink(t *testing.T) {
	got := renderRunUILink("old run", "r", 7, "run-20260101T000000.000000000Z")
	want := "[old run](https://agentloop.thomas-guettler.de/issues/r/7/runs/run-20260101T000000.000000000Z)"
	if got != want {
		t.Errorf("renderRunUILink = %q, want %q", got, want)
	}
}

// TestAppendRunLinks covers the three shapes of the resume-comment footer
// (issue #587): both an old and a new run, only a new run (no prior run), and
// the no-op when there is no new run name at all.
func TestAppendRunLinks(t *testing.T) {
	r := &Runner{Repo: &config.Repo{Name: "r"}}
	const prev = "run-20260101T000000.000000000Z"
	const curr = "run-20260101T010000.000000000Z"

	both := r.appendRunLinks("resuming.", prev, curr, 7)
	if !strings.Contains(both, "resuming.") {
		t.Errorf("note text should be preserved, got %q", both)
	}
	if !strings.Contains(both, "/runs/"+prev+")") || !strings.Contains(both, "[old run]") {
		t.Errorf("expected an old-run link, got %q", both)
	}
	if !strings.Contains(both, "/runs/"+curr+")") || !strings.Contains(both, "[new run]") {
		t.Errorf("expected a new-run link, got %q", both)
	}

	// No prior run: only the new-run link, no "old run" bullet.
	first := r.appendRunLinks("resuming.", "", curr, 7)
	if strings.Contains(first, "[old run]") {
		t.Errorf("first attempt must not carry an old-run link, got %q", first)
	}
	if !strings.Contains(first, "[new run]") {
		t.Errorf("expected a new-run link on the first attempt, got %q", first)
	}

	// No new run name → note returned unchanged.
	if got := r.appendRunLinks("resuming.", prev, "", 7); got != "resuming." {
		t.Errorf("empty currName must leave the note unchanged, got %q", got)
	}
}

// TestEscalationUILinkFromRunDir covers the issue #703 contract on
// escalation comments: when a per-issue run directory exists,
// escalationUILink deep-links the failing run so the reader lands on the
// per-run WebUI page (transcript, stderr tail, worker-pod log).
func TestEscalationUILinkFromRunDir(t *testing.T) {
	r := &Runner{
		Repo:      &config.Repo{Name: "r"},
		IssuesDir: filepath.Join(t.TempDir(), "issues"),
	}
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	runDir, err := r.store(7).CreateRun(start)
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	got := r.escalationUILink(7)
	wantPrefix := "[View detailed output in AgentLoop UI](https://agentloop.thomas-guettler.de/issues/r/7/runs/"
	if !strings.HasPrefix(got, wantPrefix) {
		t.Errorf("escalationUILink prefix mismatch: got %q, want prefix %q", got, wantPrefix)
	}
	if !strings.Contains(got, filepath.Base(runDir)+")") {
		t.Errorf("escalationUILink should end with the run dir name %q: got %q",
			filepath.Base(runDir), got)
	}
}

// TestEscalationUILinkNoRunDir covers the fallback path (issue #703): when no
// per-issue run directory exists (multi-label quarantine, automerge budget
// exhaustion, ...), the escalation comment still gets a link into the WebUI —
// the issue-level page.
func TestEscalationUILinkNoRunDir(t *testing.T) {
	r := &Runner{
		Repo:      &config.Repo{Name: "r"},
		IssuesDir: filepath.Join(t.TempDir(), "issues"),
	}
	got := r.escalationUILink(7)
	want := "[Open in AgentLoop UI](https://agentloop.thomas-guettler.de/issues/r/7)"
	if got != want {
		t.Errorf("escalationUILink fallback = %q, want %q", got, want)
	}
}

// TestWithEscalationUILinkAppendsWhenAbsent asserts the wrapper adds a WebUI
// link to a bare note (issue #703 — the reported case where the fail() comment
// carried no link at all).
func TestWithEscalationUILinkAppendsWhenAbsent(t *testing.T) {
	r := &Runner{
		Repo:      &config.Repo{Name: "r"},
		IssuesDir: filepath.Join(t.TempDir(), "issues"),
	}
	got := r.withEscalationUILink("agentloop: something broke.", 7)
	if !strings.Contains(got, "agentloop: something broke.") {
		t.Errorf("original note text should be preserved, got %q", got)
	}
	if !strings.Contains(got, "https://agentloop.thomas-guettler.de/issues/r/7") {
		t.Errorf("expected a WebUI link into issue 7, got %q", got)
	}
}

// TestWithEscalationUILinkIdempotent asserts the wrapper is a no-op when the
// note already contains a link into the same issue's WebUI. This covers the
// callers that already ran appendRunLinks on the note (e.g. resume/retry
// paths that later escalate) and prevents duplicate links from stacking up.
func TestWithEscalationUILinkIdempotent(t *testing.T) {
	r := &Runner{
		Repo:      &config.Repo{Name: "r"},
		IssuesDir: filepath.Join(t.TempDir(), "issues"),
	}
	pre := r.appendRunLinks("agentloop: failed.", "",
		"run-20260101T000000.000000000Z", 7)
	got := r.withEscalationUILink(pre, 7)
	if got != pre {
		t.Errorf("note already carrying a WebUI link must be unchanged; got %q, want %q", got, pre)
	}
	// Also unchanged when the note carries an issue-level link (the plain
	// [Open in AgentLoop UI] form, e.g. from a caller that wrapped its own
	// note manually).
	preIssue := "agentloop: failed.\n\n" + renderUILinkSection("r", 7)
	if got := r.withEscalationUILink(preIssue, 7); got != preIssue {
		t.Errorf("issue-level link should also be honoured as idempotent; got %q, want %q", got, preIssue)
	}
}

// TestQuarantineOnePostsUILink asserts the end-to-end guarantee from issue
// #703 on a bare-note escalation path: quarantineOne (the multi-label case)
// used to post a comment with NO link to the WebUI, so an operator had to
// hunt for the detailed output manually. After the fix, every fail() comment
// carries a WebUI link — issue-level in this case because no run has been
// created yet.
func TestQuarantineOnePostsUILink(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-done", "loop/code")
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{planPrompt(), codePrompt()}
	r.stats = newTickStats()

	issue := *f.issues[1]
	if err := r.quarantineOne(context.Background(), issue); err != nil {
		t.Fatalf("quarantineOne: %v", err)
	}
	if len(f.comments[1]) != 1 {
		t.Fatalf("expected 1 escalation comment; got %d: %v", len(f.comments[1]), f.comments[1])
	}
	body := f.comments[1][0]
	wantLink := "[Open in AgentLoop UI](https://agentloop.thomas-guettler.de/issues/r/1)"
	if !strings.Contains(body, wantLink) {
		t.Errorf("escalation comment must carry the WebUI link %q, got:\n%s", wantLink, body)
	}
	if !strings.Contains(body, restartFooter) {
		t.Errorf("escalation comment must carry the restart footer, got:\n%s", body)
	}
	// Sanity: the multi-label reason must still be present.
	if !strings.Contains(body, "multiple loop/* labels") {
		t.Errorf("original quarantine reason should be preserved, got:\n%s", body)
	}
	// Link must sit above the restart footer so the reader sees the
	// diagnostic pointer before the how-to-retry line.
	if strings.Index(body, wantLink) >= strings.Index(body, restartFooter) {
		t.Errorf("WebUI link must appear before the restart footer, got:\n%s", body)
	}
}

// TestFailNoDoubleLinkWhenNotePreDecorated asserts idempotency on the fail()
// side (issue #703): a note that already carries an appendRunLinks-style
// per-run link must NOT get a second WebUI link stacked on top of it. This
// covers the retryOrFail / handleInfraFailure / handleTimeout paths that
// still add run-links themselves for the non-escalation branches — if that
// pre-decorated note is later reused verbatim on an escalation, we still
// only want one link.
func TestFailNoDoubleLinkWhenNotePreDecorated(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan")
	r := newRunner(t, f, "")
	r.stats = newTickStats()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	runDir, err := r.store(1).CreateRun(start)
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	preDecorated := r.appendRunLinks("agentloop: failed.", "",
		filepath.Base(runDir), 1)

	issue := *f.issues[1]
	if err := r.fail(context.Background(), issue, preDecorated); err != nil {
		t.Fatalf("fail: %v", err)
	}
	if len(f.comments[1]) != 1 {
		t.Fatalf("expected 1 escalation comment; got %d", len(f.comments[1]))
	}
	body := f.comments[1][0]
	// Exactly one WebUI link into this issue (the caller-supplied
	// "[new run](.../runs/...)") must appear — no extra
	// "View detailed output" line stacked on top.
	if count := strings.Count(body, "https://agentloop.thomas-guettler.de/issues/r/1"); count != 1 {
		t.Errorf("expected exactly one WebUI link, got %d in:\n%s", count, body)
	}
}

// TestEscalationReason asserts the Web UI reason extractor (issue #1317)
// recognises an agentloop escalation comment and strips the restart footer and
// the appended AgentLoop UI link, leaving just the human-facing reason — and
// rejects a comment that carries no footer (so is not an escalation comment).
func TestEscalationReason(t *testing.T) {
	reason := "agentloop: the agent crashed twice in a row.\n\nLast error: boom."
	comment := withRestartFooter(reason + "\n\n" + renderUILinkSection("r", 1))

	got, ok := EscalationReason(comment)
	if !ok {
		t.Fatalf("EscalationReason should recognise an escalation comment:\n%s", comment)
	}
	if got != reason {
		t.Errorf("reason mismatch:\n got: %q\nwant: %q", got, reason)
	}
	if strings.Contains(got, restartFooter) {
		t.Errorf("restart footer must be stripped, got:\n%s", got)
	}
	if strings.Contains(got, uiLinkBaseURL) {
		t.Errorf("AgentLoop UI link must be stripped, got:\n%s", got)
	}

	// A plain human comment carries no footer, so it is not an escalation.
	if _, ok := EscalationReason("just a normal comment"); ok {
		t.Errorf("non-escalation comment must not be recognised")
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
			uiOpen + "\n[Open in AgentLoop UI](https://agentloop.thomas-guettler.de/issues/r/1)\n" + uiClose + "\n\n" +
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
	want := "[Open in AgentLoop UI](https://agentloop.thomas-guettler.de/issues/r/1)"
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
	want := "[Open in AgentLoop UI](https://agentloop.thomas-guettler.de/issues/r/1)"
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
		uiOpen + "\n[Open in AgentLoop UI](https://agentloop.thomas-guettler.de/issues/r/1)\n" + uiClose + "\n\n" +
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
