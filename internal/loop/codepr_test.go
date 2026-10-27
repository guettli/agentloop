package loop

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"

	forges "github.com/git-pkgs/forge"

	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/tracker"
)

// seedCodePR registers an open code PR on the fake at an "issue-<N>-<slug>"
// branch with the given labels, mirroring the agent's naming convention. The
// body carries the agentloop:issue-link managed block that syncCodePRIssueLink
// stamps on every loop-opened code PR, so the reaper's codePROpenedByLoop gate
// recognises it as the loop's own PR. Returns the PR's assigned number.
func seedCodePR(f *fakeTracker, issueNum int, slug string, labels ...string) int {
	num := f.nextPRNumber
	f.nextPRNumber++
	branch := "issue-" + strconv.Itoa(issueNum) + "-" + slug
	body := "<!-- " + issueLinkMarker + " -->\nCloses #" + strconv.Itoa(issueNum) +
		"\n<!-- /" + issueLinkMarker + " -->\n\nPR body"
	pr := &fakePR{
		Number:  num,
		Head:    branch,
		Base:    "main",
		Title:   "feat: ...",
		Body:    body,
		Labels:  append([]string(nil), labels...),
		HTMLURL: "http://pr/" + branch,
	}
	f.prsByNumber[num] = pr
	f.prsByPrefix[branch] = &tracker.PR{
		Number:  num,
		Head:    branch,
		HTMLURL: pr.HTMLURL,
	}
	return num
}

// codePromptForReconcile mirrors a non-plan (code-emitting) prompt. The
// reconcile fires on every loop, so we only need at least one prompt wired
// up so the runner has a valid label state-machine to exercise.
func codePromptForReconcile() *config.Prompt {
	p := planPrompt()
	p.Name = "code"
	p.InputLabel = "loop/code"
	p.InProcessLabel = "loop/code-in-process"
	p.OutputLabel = "loop/code-done"
	p.UpdateIssueBody = false
	return p
}

// TestReconcileCodePRsClosesWhenIssueClosed: a code PR whose owning issue has
// been closed (superseded, closed by hand, or the work landed under another
// PR) must be closed with a short comment and have its head branch deleted.
// This is the PR #283 / issue #246 scenario from #311.
func TestReconcileCodePRsClosesWhenIssueClosed(t *testing.T) {
	f := newFake()
	f.add(246, "guettli", "closed", "loop/code-ci-pending", SupervisorLabel, "automerge")
	prNum := seedCodePR(f, 246, "close-stale-plan-prs")

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codePromptForReconcile()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if len(f.closedPRs) != 1 || f.closedPRs[0] != prNum {
		t.Fatalf("closedPRs = %v, want [%d]", f.closedPRs, prNum)
	}
	got := f.comments[prNum]
	if len(got) != 1 || got[0] != codePRClosedComment {
		t.Errorf("code PR comment = %v, want exactly %q", got, codePRClosedComment)
	}
	wantBranch := "issue-246-close-stale-plan-prs"
	if len(f.deletedBranches) != 1 || f.deletedBranches[0] != wantBranch {
		t.Errorf("deletedBranches = %v, want [%q]", f.deletedBranches, wantBranch)
	}
}

// TestReconcileCodePRsClosesWhenIssueMissing: a code PR whose head branch
// references an issue the tracker no longer knows about is orphaned and must
// be reaped. Models a hand-deleted issue or a stale branch the agent left
// behind.
func TestReconcileCodePRsClosesWhenIssueMissing(t *testing.T) {
	f := newFake()
	// No issue added — GetIssue will return forges.ErrNotFound.
	prNum := seedCodePR(f, 42, "fix-things")

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codePromptForReconcile()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if len(f.closedPRs) != 1 || f.closedPRs[0] != prNum {
		t.Fatalf("closedPRs = %v, want [%d]", f.closedPRs, prNum)
	}
	if len(f.deletedBranches) != 1 || f.deletedBranches[0] != "issue-42-fix-things" {
		t.Errorf("deletedBranches = %v, want [%q]", f.deletedBranches, "issue-42-fix-things")
	}
}

// TestReconcileCodePRsLeavesNonLoopPRAlone reproduces #1071: a human's
// follow-up PR sits on an "issue-<N>-<slug>" branch whose issue was closed
// minutes earlier by the first PR of a two-PR change. The branch name parses
// as a code branch and the issue is closed, so the pre-#1071 reaper would
// close the PR and delete the branch three seconds after it opened. Because
// this PR was not opened by the loop it carries no agentloop:issue-link block,
// so the reaper must now leave it entirely alone.
func TestReconcileCodePRsLeavesNonLoopPRAlone(t *testing.T) {
	f := newFake()
	f.add(1062, "guettli", "closed", "loop/code-done")
	// A hand-opened PR: same branch shape, but no managed issue-link block.
	num := f.nextPRNumber
	f.nextPRNumber++
	branch := "issue-1062-ci-viewer"
	f.prsByNumber[num] = &fakePR{
		Number:  num,
		Head:    branch,
		Base:    "main",
		Title:   "follow-up: ci viewer",
		Body:    "A human-authored follow-up PR that passed CI and is awaiting merge.",
		HTMLURL: "http://pr/" + branch,
	}
	f.prsByPrefix[branch] = &tracker.PR{
		Number:  num,
		Head:    branch,
		HTMLURL: f.prsByNumber[num].HTMLURL,
	}

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codePromptForReconcile()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if len(f.closedPRs) != 0 {
		t.Errorf("non-loop code PR must not be closed, closedPRs=%v", f.closedPRs)
	}
	if len(f.comments[num]) != 0 {
		t.Errorf("non-loop code PR must not be commented on, comments=%v", f.comments[num])
	}
	if len(f.deletedBranches) != 0 {
		t.Errorf("non-loop code PR's branch must not be deleted, deletedBranches=%v", f.deletedBranches)
	}
}

// TestReconcileCodePRsSparesPRAfterRecoveryClose covers the reap-side spare
// from #1490: when the owning ci-failure issue was auto-closed by the loop
// itself because CI went green again, the code PR is most likely the fix that
// made it green. The reaper must leave it (and its branch) alone and say so
// once, rather than closing the fix three minutes after it opened.
func TestReconcileCodePRsSparesPRAfterRecoveryClose(t *testing.T) {
	f := newFake()
	f.add(797, "guettli", "closed", "loop/code-ci-pending")
	prNum := seedCodePR(f, 797, "galaxy-fallback")

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codePromptForReconcile()}
	if err := r.store(797).Set(ciRecoveredClosedKey, "https://example.test/runs/40091931699"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run #1: %v", err)
	}

	if len(f.closedPRs) != 0 {
		t.Fatalf("spared code PR must not be closed, closedPRs = %v", f.closedPRs)
	}
	if len(f.deletedBranches) != 0 {
		t.Errorf("spared code PR's branch must not be deleted, deletedBranches = %v", f.deletedBranches)
	}
	got := f.comments[prNum]
	if len(got) != 1 || got[0] != codePRRecoveredSparedComment {
		t.Errorf("code PR comment = %v, want exactly %q", got, codePRRecoveredSparedComment)
	}
	if r.stats.codePRsSparedRecovered != 1 {
		t.Errorf("codePRsSparedRecovered = %d, want 1", r.stats.codePRsSparedRecovered)
	}

	// The spare is re-evaluated every tick for as long as the PR is open, so
	// the note must not repeat.
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run #2: %v", err)
	}
	if got := f.comments[prNum]; len(got) != 1 {
		t.Errorf("code PR comment count after two ticks = %d, want 1: %v", len(got), got)
	}
	if len(f.closedPRs) != 0 {
		t.Fatalf("spared code PR must still be open, closedPRs = %v", f.closedPRs)
	}
}

// TestReconcileCodePRsSpareStaysQuietOnNonLoopPR: the recovery spare must not
// comment on a PR the loop did not open. #1071's "leave another author's PR
// entirely alone" is unconditional, and such a PR was never a reap candidate,
// so there is nothing to explain to its author.
func TestReconcileCodePRsSpareStaysQuietOnNonLoopPR(t *testing.T) {
	f := newFake()
	f.add(797, "guettli", "closed", "loop/code-done")
	num := f.nextPRNumber
	f.nextPRNumber++
	f.prsByNumber[num] = &fakePR{
		Number:  num,
		Head:    "issue-797-galaxy-fallback",
		Base:    "main",
		Body:    "A human-authored follow-up PR with no managed issue-link block.",
		HTMLURL: "http://pr/issue-797-galaxy-fallback",
	}

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codePromptForReconcile()}
	if err := r.store(797).Set(ciRecoveredClosedKey, "https://example.test/runs/1"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if len(f.closedPRs) != 0 {
		t.Errorf("non-loop code PR must not be closed, closedPRs = %v", f.closedPRs)
	}
	if len(f.comments[num]) != 0 {
		t.Errorf("non-loop code PR must not be commented on, comments = %v", f.comments[num])
	}
	if r.stats.codePRsSparedRecovered != 0 {
		t.Errorf("codePRsSparedRecovered = %d, want 0 (nothing was spared — it was never a candidate)", r.stats.codePRsSparedRecovered)
	}
}

// TestReconcileCodePRsReapsWhenIssueDeletedDespiteMarker pins the spare's
// scope: it applies to the "issue closed" branch only. A deleted issue has no
// recovery story to appeal to, so a stale ciRecoveredClosedKey from an earlier
// episode must not keep its orphan PR alive forever.
func TestReconcileCodePRsReapsWhenIssueDeletedDespiteMarker(t *testing.T) {
	f := newFake()
	// No issue added — GetIssue returns forges.ErrNotFound.
	prNum := seedCodePR(f, 42, "fix-things")

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codePromptForReconcile()}
	if err := r.store(42).Set(ciRecoveredClosedKey, "https://example.test/runs/1"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if len(f.closedPRs) != 1 || f.closedPRs[0] != prNum {
		t.Fatalf("closedPRs = %v, want [%d]", f.closedPRs, prNum)
	}
	if got := f.comments[prNum]; len(got) != 1 || got[0] != codePRClosedComment {
		t.Errorf("code PR comment = %v, want exactly %q", got, codePRClosedComment)
	}
}

// TestReconcileCodePRsLeavesOpenIssueAlone: an issue still in an active loop
// label state (loop/code-ci-pending and friends) has the loop's normal flows
// driving it. The reaper must not touch its PR. Covers the
// "no effect on code PRs whose issue is still open and in an active label
// state" acceptance criterion from #311.
func TestReconcileCodePRsLeavesOpenIssueAlone(t *testing.T) {
	for _, label := range []string{
		"loop/code",
		"loop/code-in-process",
		"loop/code-done",
		"loop/code-ci-pending",
	} {
		t.Run(label, func(t *testing.T) {
			f := newFake()
			f.add(7, "guettli", "open", label)
			seedCodePR(f, 7, "wip")

			// stub stands in for acpx in case the "loop/code" sub-case
			// matches the prompt's InputLabel and start() would
			// otherwise exec the real binary.
			r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
			r.Repo.Prompts = []*config.Prompt{codePromptForReconcile()}

			if err := r.Run(context.Background()); err != nil {
				t.Fatalf("Run: %v", err)
			}

			if len(f.closedPRs) != 0 {
				t.Errorf("active code PR must not be closed, closedPRs=%v", f.closedPRs)
			}
			if len(f.deletedBranches) != 0 {
				t.Errorf("active code PR's branch must not be deleted, deletedBranches=%v", f.deletedBranches)
			}
		})
	}
}

// TestReconcileCodePRsLeavesEscalatedIssueAlone: an issue escalated to
// NeedSupervisor (but still open) is intentionally a human's call — they may
// want the PR open to inspect or pick up the work (#311 / #294). The reaper
// must leave it untouched.
func TestReconcileCodePRsLeavesEscalatedIssueAlone(t *testing.T) {
	f := newFake()
	f.add(8, "guettli", "open", SupervisorLabel)
	seedCodePR(f, 8, "blocked")

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codePromptForReconcile()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if len(f.closedPRs) != 0 {
		t.Errorf("escalated code PR must not be closed, closedPRs=%v", f.closedPRs)
	}
	if len(f.deletedBranches) != 0 {
		t.Errorf("escalated code PR's branch must not be deleted, deletedBranches=%v", f.deletedBranches)
	}
}

// TestReconcileCodePRsSkipsPlanPRs: a PR carrying PlanPRLabel is the
// pre-#432 do-not-merge plan-PR shape and must be left alone by the code
// reaper, even when the owning issue is closed. In practice plan PRs use
// "plan-issue-<N>" which already fails the issue-<N>- prefix, so this is
// belt-and-braces.
func TestReconcileCodePRsSkipsPlanPRs(t *testing.T) {
	f := newFake()
	f.add(9, "guettli", "closed", "loop/plan-done")
	// Seed a legacy plan PR — agentloop no longer opens these, but a
	// pre-upgrade one a human hasn't closed yet must be ignored.
	num := f.nextPRNumber
	f.nextPRNumber++
	branch := "plan-issue-9"
	f.prsByNumber[num] = &fakePR{
		Number:  num,
		Head:    branch,
		Base:    "main",
		Labels:  []string{PlanPRLabel},
		HTMLURL: "http://pr/" + branch,
	}
	f.prsByPrefix[branch] = &tracker.PR{
		Number:  num,
		Head:    branch,
		HTMLURL: f.prsByNumber[num].HTMLURL,
	}

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codePromptForReconcile()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if len(f.closedPRs) != 0 {
		t.Fatalf("code reaper must leave PlanPRLabel-marked PRs alone, closedPRs=%v", f.closedPRs)
	}
	if len(f.deletedBranches) != 0 {
		t.Errorf("code reaper must not delete a plan PR's branch: %v", f.deletedBranches)
	}
}

// TestReconcileCodePRsIgnoresUnrelatedBranches: PRs on branches that do not
// parse as "issue-<N>-..." (e.g. dependabot, manual contributions, plan
// branches with PlanPRLabel removed) must be left alone. A regression here
// would silently start closing human work.
func TestReconcileCodePRsIgnoresUnrelatedBranches(t *testing.T) {
	f := newFake()
	for _, head := range []string{
		"dependabot/npm_and_yarn/foo-1.2.3",
		"renovate/lockfile",
		"main",
		"plan-issue-1", // looks like a plan branch but has no PlanPRLabel here
		"feature/x",
	} {
		num := f.nextPRNumber
		f.nextPRNumber++
		f.prsByNumber[num] = &fakePR{
			Number: num, Head: head, Base: "main", HTMLURL: "http://pr/" + head,
		}
	}

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codePromptForReconcile()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if len(f.closedPRs) != 0 {
		t.Errorf("unrelated PRs must not be closed, closedPRs=%v", f.closedPRs)
	}
	if len(f.deletedBranches) != 0 {
		t.Errorf("unrelated branches must not be deleted: %v", f.deletedBranches)
	}
}

// TestReconcileCodePRsToleratesBranchAlreadyGone: when DeleteBranch reports
// the branch is already gone (e.g. the PR was from a fork, or a previous tick
// raced on the delete), the reap must still count as successful — the close
// happened and that is what matters. A propagated ErrNotFound would put the
// reaper into a permanent retry loop on the same dead branch.
func TestReconcileCodePRsToleratesBranchAlreadyGone(t *testing.T) {
	f := newFake()
	f.add(11, "guettli", "closed")
	prNum := seedCodePR(f, 11, "x")
	f.deleteBranchErr["issue-11-x"] = forges.ErrNotFound

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codePromptForReconcile()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if len(f.closedPRs) != 1 || f.closedPRs[0] != prNum {
		t.Fatalf("closedPRs = %v, want [%d]", f.closedPRs, prNum)
	}
	// The branch delete returned ErrNotFound, so deletedBranches must stay
	// empty (the fake only records successful deletes).
	if len(f.deletedBranches) != 0 {
		t.Errorf("deletedBranches recorded a delete that returned ErrNotFound: %v", f.deletedBranches)
	}
}

// TestReconcileCodePRsIdempotent: a second tick on the same fixture must be a
// no-op — the previous tick already closed the PR, so the rescan must not
// re-comment or re-delete. ClosePR on the fake drops the PR from prsByNumber,
// so a subsequent ListOpenPRs no longer sees it (mirrors the production
// "ListPRsByLabel only returns open PRs" semantics).
func TestReconcileCodePRsIdempotent(t *testing.T) {
	f := newFake()
	f.add(12, "guettli", "closed")
	prNum := seedCodePR(f, 12, "y")

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codePromptForReconcile()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run #1: %v", err)
	}
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run #2: %v", err)
	}

	if len(f.closedPRs) != 1 || f.closedPRs[0] != prNum {
		t.Fatalf("closedPRs after two ticks = %v, want one entry %d", f.closedPRs, prNum)
	}
	if got := f.comments[prNum]; len(got) != 1 {
		t.Errorf("code PR comment count = %d, want 1 (no duplicates on rescan): %v", len(got), got)
	}
	if len(f.deletedBranches) != 1 {
		t.Errorf("deletedBranches count = %d, want 1 (no duplicate delete on rescan): %v", len(f.deletedBranches), f.deletedBranches)
	}
}

// TestReconcileCodePRsListError: a list error must be surfaced from Run() so
// an operator sees the failure in the tick error log, but it must not abort
// the rest of the tick (the error is wrapped through errors.Join in Run()).
func TestReconcileCodePRsListError(t *testing.T) {
	f := newFake()
	f.listOpenPRsErr = errors.New("forge unavailable")

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codePromptForReconcile()}

	err := r.Run(context.Background())
	if err == nil {
		t.Fatal("Run: want error, got nil")
	}
	msg := err.Error()
	if !strings.Contains(msg, "reconcile code PRs") || !strings.Contains(msg, "forge unavailable") {
		t.Errorf("Run error = %q, want it to wrap reconcile-code-PRs and the list failure", err)
	}
}

// TestIssueFromCodeBranch exercises the small parser that recovers the issue
// number from a code branch name. It is the only identity information the
// reaper gets out of forges.PullRequest, so a regression here would silently
// stop reaping orphan code PRs.
func TestIssueFromCodeBranch(t *testing.T) {
	cases := []struct {
		in       string
		wantNum  int
		wantOk   bool
		describe string
	}{
		{"issue-246-close-stale-plan-prs", 246, true, "canonical agent branch"},
		{"issue-1-foo", 1, true, "minimal slug"},
		{"issue-12345-multi-digit", 12345, true, "multi-digit"},
		{"issue-7", 7, true, "no slug"},
		{"issue-7-", 7, true, "trailing dash, empty slug"},
		{"issue-0-zero", 0, false, "zero rejected"},
		{"issue--foo", 0, false, "empty number"},
		{"issue-abc-foo", 0, false, "non-numeric"},
		{"issue-", 0, false, "missing number"},
		{"issue", 0, false, "no separator"},
		{"plan-issue-1", 0, false, "plan branch shape excluded"},
		{"main", 0, false, "unrelated"},
		{"feature/issue-1-x", 0, false, "prefix not at start"},
		{"", 0, false, "empty"},
	}
	for _, tc := range cases {
		t.Run(tc.describe, func(t *testing.T) {
			gotNum, gotOk := issueFromCodeBranch(tc.in)
			if gotNum != tc.wantNum || gotOk != tc.wantOk {
				t.Errorf("issueFromCodeBranch(%q) = (%d, %v), want (%d, %v)",
					tc.in, gotNum, gotOk, tc.wantNum, tc.wantOk)
			}
		})
	}
}
