package loop

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/meta"
	"github.com/guettli/agentloop/internal/tracker"
)

// TestWritePlanCommitBypassesPreCommitHooks guards the plan flow against the
// target project's pre-commit hooks. The clone agentloop reuses has the
// project's hooks installed (ActivatePreCommit) so the agent's *code* commits
// run real checks; the plan commit, which only writes the review-only
// ISSUE-N.md artifact, must NOT run them — otherwise a failing project hook
// (e.g. a Dagger lint that can't start in the pod) blocks every plan.
func TestWritePlanCommitBypassesPreCommitHooks(t *testing.T) {
	origin := initOrigin(t)

	dir := filepath.Join(t.TempDir(), "clone")
	runGit(t, "", "clone", origin, dir)

	// A pre-commit hook that always fails — stands in for the project's
	// Dagger-based dart-check that can't run in the deployed pod.
	hook := filepath.Join(dir, ".git", "hooks", "pre-commit")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	err := writePlanCommit(context.Background(), dir,
		planBranchName(1), "main", planFilePath(1), "the plan\n", "plan: #1", "")
	if err != nil {
		t.Fatalf("writePlanCommit with failing pre-commit hook: %v", err)
	}

	// The plan branch must have been pushed to origin with the plan file.
	if got := gitShow(t, origin, planBranchName(1), planFilePath(1)); got != "the plan\n" {
		t.Fatalf("plan file content = %q, want %q", got, "the plan\n")
	}
}

// TestRecordCodePR verifies the code-pr-* meta keys are persisted so the
// Web UI can link to the work product (issue #135). Re-running with the
// same values is a no-op; the keys must reflect any later update.
func TestRecordCodePR(t *testing.T) {
	st := meta.New(t.TempDir())

	if err := recordCodePR(st, 222, "https://example.com/x/y/pull/222"); err != nil {
		t.Fatalf("recordCodePR: %v", err)
	}
	if got, ok, _ := st.Get(codePRNumberKey); !ok || got != "222" {
		t.Errorf("codePRNumberKey = %q ok=%v, want %q true", got, ok, "222")
	}
	if got, ok, _ := st.Get(codePRURLKey); !ok || got != "https://example.com/x/y/pull/222" {
		t.Errorf("codePRURLKey = %q ok=%v, want URL true", got, ok)
	}

	// Number=0 is a no-op (no PR discovered yet).
	if err := recordCodePR(meta.New(t.TempDir()), 0, "ignored"); err != nil {
		t.Fatalf("recordCodePR with number=0: %v", err)
	}

	// Updating an existing record overwrites both keys.
	if err := recordCodePR(st, 333, "https://example.com/x/y/pull/333"); err != nil {
		t.Fatalf("recordCodePR overwrite: %v", err)
	}
	if got, _, _ := st.Get(codePRNumberKey); got != "333" {
		t.Errorf("codePRNumberKey after update = %q, want %q", got, "333")
	}
	if got, _, _ := st.Get(codePRURLKey); got != "https://example.com/x/y/pull/333" {
		t.Errorf("codePRURLKey after update = %q, want updated URL", got)
	}
}

// planPromptForReconcile mirrors a plan prompt that emits do-not-merge plan
// PRs (UpdateIssueBody=true). The reconcile only fires on loops that
// contain at least one such prompt.
func planPromptForReconcile() *config.Prompt {
	p := planPrompt()
	p.UpdateIssueBody = true
	return p
}

// seedPlanPR registers a plan PR on the fake at the canonical "plan-issue-N"
// head branch and label, mirroring publishPlanPR's bookkeeping. Returns the
// PR's assigned number for assertion.
func seedPlanPR(f *fakeTracker, issueNum int) int {
	num := f.nextPRNumber
	f.nextPRNumber++
	pr := &fakePR{
		Number:  num,
		Head:    planBranchName(issueNum),
		Base:    "main",
		Title:   "Plan: ...",
		Labels:  []string{PlanPRLabel},
		HTMLURL: "http://pr/" + planBranchName(issueNum),
	}
	f.prsByNumber[num] = pr
	f.prsByPrefix[pr.Head] = &tracker.PR{
		Number:  num,
		Head:    pr.Head,
		HTMLURL: pr.HTMLURL,
	}
	return num
}

// TestReconcilePlanPRsClosesWhenIssueClosed: a do-not-merge plan PR whose
// issue has been closed (e.g. via the close-on-merge path from #244) is no
// longer needed for review and must be closed, with a short comment
// explaining why.
func TestReconcilePlanPRsClosesWhenIssueClosed(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "closed", "loop/plan-done")
	prNum := seedPlanPR(f, 1)

	r := newRunner(t, f, "")
	r.Loop.Prompts = []*config.Prompt{planPromptForReconcile()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if len(f.closedPRs) != 1 || f.closedPRs[0] != prNum {
		t.Fatalf("closedPRs = %v, want [%d]", f.closedPRs, prNum)
	}
	got := f.comments[prNum]
	if len(got) != 1 || got[0] != planPRClosedComment {
		t.Errorf("plan PR comment = %v, want exactly %q", got, planPRClosedComment)
	}
}

// TestReconcilePlanPRsClosesWhenAdvancedToCode: an issue that has left the
// plan stage (carries loop/code* but no loop/plan*) means the plan was
// accepted/consumed, so its plan PR must be closed.
func TestReconcilePlanPRsClosesWhenAdvancedToCode(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code")
	prNum := seedPlanPR(f, 1)

	r := newRunner(t, f, "")
	r.Loop.Prompts = []*config.Prompt{planPromptForReconcile()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if len(f.closedPRs) != 1 || f.closedPRs[0] != prNum {
		t.Fatalf("closedPRs = %v, want [%d]", f.closedPRs, prNum)
	}
	if got := f.comments[prNum]; len(got) != 1 || got[0] != planPRClosedComment {
		t.Errorf("plan PR comment = %v, want exactly %q", got, planPRClosedComment)
	}
}

// TestReconcilePlanPRsKeepsActivePlanPROpen: while the issue is still in
// the plan stage (carries loop/plan, loop/plan-in-process, or loop/plan-done
// without any further advancement), the plan PR is in use for review and
// must NOT be closed.
func TestReconcilePlanPRsKeepsActivePlanPROpen(t *testing.T) {
	for _, stageLabel := range []string{
		"loop/plan",
		"loop/plan-in-process",
		"loop/plan-done",
	} {
		t.Run(stageLabel, func(t *testing.T) {
			f := newFake()
			f.add(1, "guettli", "open", stageLabel)
			seedPlanPR(f, 1)

			// stub stands in for acpx: the "loop/plan" sub-case
			// matches the plan prompt's InputLabel and the runner
			// would otherwise exec the real binary, which is absent
			// in CI. The other sub-cases never reach dispatch, but
			// passing a stub for all of them keeps the setup uniform.
			r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
			r.Loop.Prompts = []*config.Prompt{planPromptForReconcile()}

			if err := r.Run(context.Background()); err != nil {
				t.Fatalf("Run: %v", err)
			}

			if len(f.closedPRs) != 0 {
				t.Errorf("active plan PR must not be closed, closedPRs=%v", f.closedPRs)
			}
		})
	}
}

// TestReconcilePlanPRsIdempotent: a second tick on the same fixture must
// be a no-op — the previous tick already closed the PR, so the rescan must
// not re-comment or error out (matches the "ListPRsByLabel only returns
// open PRs" semantics).
func TestReconcilePlanPRsIdempotent(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "closed", "loop/plan-done")
	prNum := seedPlanPR(f, 1)

	r := newRunner(t, f, "")
	r.Loop.Prompts = []*config.Prompt{planPromptForReconcile()}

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
		t.Errorf("plan PR comment count = %d, want 1 (no duplicates on rescan): %v", len(got), got)
	}
}

// TestReconcilePlanPRsIgnoresUnrelatedDoNotMergePRs: an open PR carrying
// the do-not-merge label but on a non-plan branch (e.g. a human-applied
// label on an unrelated PR) is not ours to close. The reconcile must skip
// it without erroring.
func TestReconcilePlanPRsIgnoresUnrelatedDoNotMergePRs(t *testing.T) {
	f := newFake()
	// A do-not-merge PR on an unrelated branch — agentloop did not open this.
	num := f.nextPRNumber
	f.nextPRNumber++
	f.prsByNumber[num] = &fakePR{
		Number:  num,
		Head:    "human/wip",
		Base:    "main",
		Labels:  []string{PlanPRLabel},
		HTMLURL: "http://pr/human-wip",
	}

	r := newRunner(t, f, "")
	r.Loop.Prompts = []*config.Prompt{planPromptForReconcile()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if len(f.closedPRs) != 0 {
		t.Errorf("unrelated do-not-merge PR must not be closed: %v", f.closedPRs)
	}
}

// TestReconcilePlanPRsHandlesDeletedIssue: when the plan PR's issue has
// been deleted from the tracker (rare but possible), the PR has no
// reviewable context left — close it.
func TestReconcilePlanPRsHandlesDeletedIssue(t *testing.T) {
	f := newFake()
	// No issue added — GetIssue will return forges.ErrNotFound.
	prNum := seedPlanPR(f, 1)

	r := newRunner(t, f, "")
	r.Loop.Prompts = []*config.Prompt{planPromptForReconcile()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if len(f.closedPRs) != 1 || f.closedPRs[0] != prNum {
		t.Fatalf("closedPRs = %v, want [%d]", f.closedPRs, prNum)
	}
}

// TestIssueFromPlanBranch exercises the small parser that recovers the
// issue number from a plan branch name. It is the only piece of identity
// information the reconcile gets out of forges.PullRequest, so a regression
// here would silently stop reaping plan PRs.
func TestIssueFromPlanBranch(t *testing.T) {
	cases := []struct {
		in       string
		wantNum  int
		wantOk   bool
		describe string
	}{
		{"plan-issue-1", 1, true, "canonical"},
		{"plan-issue-12345", 12345, true, "multi-digit"},
		{"plan-issue-0", 0, false, "zero rejected"},
		{"plan-issue-", 0, false, "missing number"},
		{"plan-issue-abc", 0, false, "non-numeric"},
		{"issue-1-foo", 0, false, "code branch shape"},
		{"main", 0, false, "unrelated"},
		{"", 0, false, "empty"},
	}
	for _, tc := range cases {
		t.Run(tc.describe, func(t *testing.T) {
			gotNum, gotOk := issueFromPlanBranch(tc.in)
			if gotNum != tc.wantNum || gotOk != tc.wantOk {
				t.Errorf("issueFromPlanBranch(%q) = (%d, %v), want (%d, %v)",
					tc.in, gotNum, gotOk, tc.wantNum, tc.wantOk)
			}
		})
	}
}
