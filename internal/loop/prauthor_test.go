package loop

import (
	"context"
	"testing"

	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/tracker"
)

// Tests for guettli/agentloop#1596 gap 1: only an allowlisted author's PR can
// become an issue's PR, and a review approval only covers the PR and head it
// was given.

// Forge logins are case-insensitive, so the allowlist match is too — the same
// rule as the Web UI's authorizedLogin.
func TestLoginAllowedIsCaseInsensitive(t *testing.T) {
	r := newRunner(t, newFake(), "")
	r.Repo.Config.Usernames = []string{"guettli"}
	r.Repo.Config.BotUsernames = []string{"agentloopapp[bot]"}
	for login, want := range map[string]bool{
		"guettli":           true,
		"Guettli":           true,
		"GUETTLI":           true,
		"AgentLoopApp[bot]": true,
		"mallory":           false,
		"":                  false,
	} {
		if got := r.loginAllowed(login); got != want {
			t.Errorf("loginAllowed(%q) = %v, want %v", login, got, want)
		}
	}
	if !r.acceptPR(tracker.PR{Number: 1, Author: "GuEtTlI"}) {
		t.Error("acceptPR must match the PR author case-insensitively")
	}
}

// A stranger's PR on the issue's "issue-<N>-" branch prefix is not the issue's
// PR: auto-merge must not merge it, even though CI is green and it is mergeable.
func TestAutoMergeIgnoresStrangerPRWithMatchingBranch(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done")
	seedReadyPR(f, "7", "abc", tracker.CIStatusSuccess, tracker.MergeableYes, "automerge")
	f.prsByPrefix["issue-1-"].Author = "mallory"

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithAutoMergePrompt()}
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(f.merged) != 0 {
		t.Fatalf("a stranger's PR was merged: %+v", f.merged)
	}
	if len(f.closed) != 0 {
		t.Fatalf("the issue must not be closed on a stranger's PR: %+v", f.closed)
	}
}

// A stranger's PR that matches the prefix too — and comes first in the scan —
// must not hide the allowlisted PR: the lookup skips it and the real PR merges.
func TestAutoMergePicksAllowlistedPROverStranger(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done")
	seedReadyPR(f, "7", "abc", tracker.CIStatusSuccess, tracker.MergeableYes, "automerge")
	f.prsByPrefixCandidates = map[string][]*tracker.PR{
		"issue-1-": {{Number: 3, Head: "issue-1-evil", HeadSHA: "evil", Author: "mallory"}},
	}
	f.prsByPrefix["issue-1-"].Author = "GUETTLI" // case differs from the allowlist

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithAutoMergePrompt()}
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(f.merged) != 1 || f.merged[0].Number != 7 {
		t.Fatalf("want exactly the allowlisted PR #7 merged, got %+v", f.merged)
	}
	if _, logged := skippedPRsLogged.Load(r.Repo.Name + "#3@mallory"); !logged {
		t.Error("the skipped stranger PR should have been logged")
	}
}

// The open-PR sweeps that map PRs to issues by branch (reaper, misnamed-branch
// check, fix-in-flight guard) see only allowlisted authors' PRs.
func TestAllowedOpenPRsDropsStrangers(t *testing.T) {
	f := newFake()
	f.prsByNumber[5] = &fakePR{Number: 5, Head: "issue-1-mine"}
	f.prsByNumber[6] = &fakePR{Number: 6, Head: "issue-1-evil"}
	f.prAuthors = map[int]string{6: "mallory"}
	r := newRunner(t, f, "")

	prs, err := r.allowedOpenPRs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(prs) != 1 || prs[0].Number != 5 {
		t.Fatalf("allowedOpenPRs = %+v, want only #5", prs)
	}
}

// A stranger's PR on a misnamed branch ("fix/1492-...") must not escalate the
// issue as if the agent had misnamed its own PR.
func TestCIGateMisnamedStrangerPRDoesNotEscalate(t *testing.T) {
	f := newFake()
	f.add(1492, "guettli", "open", "loop/code-ci-pending")
	f.prsByNumber[1497] = &fakePR{Number: 1497, Head: "fix/1492-evil"}
	f.prAuthors = map[int]string{1497: "mallory"}

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithCIGatePrompt()}
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1492); contains(got, SupervisorLabel) {
		t.Fatalf("a stranger's PR must not escalate the issue: %v", got)
	}
}

// reviewGateCase runs one auto-merge tick on a review-wired repo with the given
// recorded approval (and optional loop-advance marker) against PR #7 at head
// abc123, and reports whether it merged.
func reviewGateCase(t *testing.T, approval, advance string) (*Runner, bool) {
	t.Helper()
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done", "automerge")
	seedReadyPR(f, "7", "abc123", tracker.CIStatusSuccess, tracker.MergeableYes, "automerge")
	r := reviewRunner(t, f)
	if err := r.store(1).Set(reviewApprovedKey, approval); err != nil {
		t.Fatal(err)
	}
	if advance != "" {
		if err := r.store(1).Set(reviewApprovalAdvanceKey, advance); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	return r, len(f.merged) == 1 && f.merged[0].Number == 7
}

// The approval is bound to a PR and head: it does not carry over to another PR
// on the same prefix, to commits pushed after the review, or from a legacy
// unbound record.
func TestReviewApprovalBoundToPRAndHead(t *testing.T) {
	cases := []struct {
		name     string
		approval string
		want     bool
	}{
		{"same PR and head", "review@2026-10-02T00:00:00Z pr=7 sha=abc123", true},
		{"different PR", "review@2026-10-02T00:00:00Z pr=3 sha=abc123", false},
		{"new commits", "review@2026-10-02T00:00:00Z pr=7 sha=old999", false},
		{"unbound legacy record", "review@2026-10-02T00:00:00Z", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, merged := reviewGateCase(t, c.approval, ""); merged != c.want {
				t.Errorf("merged = %v, want %v", merged, c.want)
			}
		})
	}
}

// A head the loop advanced itself (forge-side branch update, healing run)
// re-binds the approval once instead of holding the PR for a human.
func TestReviewApprovalFollowsLoopAdvancedHead(t *testing.T) {
	r, merged := reviewGateCase(t, "review@2026-10-02T00:00:00Z pr=7 sha=old999", "old999")
	if !merged {
		t.Fatal("a head the loop advanced itself should keep the approval")
	}
	got, _, _ := r.store(1).Get(reviewApprovedKey)
	if pr, sha, ok := parseReviewApproval(got); !ok || pr != 7 || sha != "abc123" {
		t.Errorf("approval = %q, want it re-bound to abc123", got)
	}
	if _, ok, _ := r.store(1).Get(reviewApprovalAdvanceKey); ok {
		t.Error("the advance marker is single-use and should be cleared")
	}
	// A marker for some other head does not launder an unrelated push.
	if _, merged := reviewGateCase(t, "review@2026-10-02T00:00:00Z pr=7 sha=old999", "other"); merged {
		t.Error("an advance marker for a different head must not re-bind the approval")
	}
}

// noteLoopAdvancesReviewedHead arms the marker only for the approved PR and head.
func TestNoteLoopAdvancesReviewedHead(t *testing.T) {
	r := newRunner(t, newFake(), "")
	st := r.store(1)
	if err := st.Set(reviewApprovedKey, "review@x pr=7 sha=abc"); err != nil {
		t.Fatal(err)
	}
	r.noteLoopAdvancesReviewedHead(1, &tracker.PR{Number: 8, HeadSHA: "abc"})
	if _, ok, _ := st.Get(reviewApprovalAdvanceKey); ok {
		t.Fatal("a different PR must not arm the re-bind")
	}
	r.noteLoopAdvancesReviewedHead(1, &tracker.PR{Number: 7, HeadSHA: "abc"})
	if v, _, _ := st.Get(reviewApprovalAdvanceKey); v != "abc" {
		t.Fatalf("advance marker = %q, want abc", v)
	}
}
