package loop

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/lock"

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
// recorded approval against PR #7 at head abc123, and reports whether it
// merged. setup, when non-nil, adjusts the fake and runner before the tick.
func reviewGateCase(t *testing.T, approval string, setup func(*fakeTracker, *Runner)) (*Runner, *fakeTracker, bool) {
	t.Helper()
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done", "automerge")
	seedReadyPR(f, "7", "abc123", tracker.CIStatusSuccess, tracker.MergeableYes, "automerge")
	r := reviewRunner(t, f)
	if err := r.store(1).Set(reviewApprovedKey, approval); err != nil {
		t.Fatal(err)
	}
	if setup != nil {
		setup(f, r)
	}
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	return r, f, len(f.merged) == 1 && f.merged[0].Number == 7
}

// armAdvance sets the loop-advance marker for sha, armed age ago.
func armAdvance(t *testing.T, r *Runner, sha string, age time.Duration) {
	t.Helper()
	if err := r.store(1).Set(reviewApprovalAdvanceKey, sha+" "+r.now().Add(-age).UTC().Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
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
			_, f, merged := reviewGateCase(t, c.approval, nil)
			if merged != c.want {
				t.Errorf("merged = %v, want %v", merged, c.want)
			}
			if merged && f.merged[0].SHA != "abc123" {
				t.Errorf("merge pinned to %q, want abc123", f.merged[0].SHA)
			}
		})
	}
}

// A head the loop's own branch update produced re-binds the approval once —
// only within the window and only when it still contains the reviewed commit.
func TestReviewApprovalFollowsLoopAdvancedHead(t *testing.T) {
	const approval = "review@2026-10-02T00:00:00Z pr=7 sha=old999"
	r, _, merged := reviewGateCase(t, approval, func(f *fakeTracker, r *Runner) {
		f.ancestors = map[string]bool{"old999..abc123": true}
		armAdvance(t, r, "old999", time.Minute)
	})
	if !merged {
		t.Fatal("a head the loop's branch update produced should keep the approval")
	}
	got, _, _ := r.store(1).Get(reviewApprovedKey)
	if pr, sha, ok := parseReviewApproval(got); !ok || pr != 7 || sha != "abc123" {
		t.Errorf("approval = %q, want it re-bound to abc123", got)
	}
	if _, ok, _ := r.store(1).Get(reviewApprovalAdvanceKey); ok {
		t.Error("the advance marker is single-use and should be cleared")
	}

	for name, setup := range map[string]func(*fakeTracker, *Runner){
		"marker for another head": func(f *fakeTracker, r *Runner) {
			f.ancestors = map[string]bool{"old999..abc123": true}
			armAdvance(t, r, "other", time.Minute)
		},
		"reviewed commit not in new head": func(_ *fakeTracker, r *Runner) {
			armAdvance(t, r, "old999", time.Minute)
		},
		"marker expired": func(f *fakeTracker, r *Runner) {
			f.ancestors = map[string]bool{"old999..abc123": true}
			armAdvance(t, r, "old999", 2*reviewApprovalAdvanceWindow)
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, _, merged := reviewGateCase(t, approval, setup)
			if merged {
				t.Fatal("the approval must not follow this head")
			}
			if _, ok, _ := r.store(1).Get(reviewApprovalAdvanceKey); ok {
				t.Error("a head change consumes the marker even when it does not re-bind")
			}
		})
	}
}

// A marker left armed by a branch update that never moved the head is dropped
// once it expires, so a later foreign push cannot ride on it.
func TestReviewApprovalStaleAdvanceMarkerDoesNotLaunderLaterPush(t *testing.T) {
	const approval = "review@2026-10-02T00:00:00Z pr=7 sha=abc123"
	r, _, merged := reviewGateCase(t, approval, func(_ *fakeTracker, r *Runner) {
		armAdvance(t, r, "abc123", 2*reviewApprovalAdvanceWindow)
	})
	if !merged {
		t.Fatal("the unchanged, approved head should merge")
	}
	if _, ok, _ := r.store(1).Get(reviewApprovalAdvanceKey); ok {
		t.Fatal("an expired marker on an unchanged head should be dropped")
	}
	// The same expired marker, but someone pushed on top of the reviewed
	// commit: held for a human even though the new head contains it.
	_, _, merged = reviewGateCase(t, "review@2026-10-02T00:00:00Z pr=7 sha=old999", func(f *fakeTracker, r *Runner) {
		f.ancestors = map[string]bool{"old999..abc123": true}
		armAdvance(t, r, "old999", 2*reviewApprovalAdvanceWindow)
	})
	if merged {
		t.Fatal("a push after an expired loop update must not inherit the approval")
	}
}

// CI on the branch update's merge commit can take longer than the window. The
// window measures when the new head was first seen, not when CI turned green,
// so slow CI keeps the approval (#970 must not come back).
func TestReviewApprovalSurvivesCISlowerThanWindow(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done", "automerge")
	f.ancestors = map[string]bool{"old999..merge1": true}
	r := reviewRunner(t, f)
	seedReadyPR(f, "7", "merge1", tracker.CIStatusPending, tracker.MergeableYes, "automerge")
	clock := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	r.Now = func() time.Time { return clock }
	if err := r.store(1).Set(reviewApprovedKey, "review@2026-10-02T00:00:00Z pr=7 sha=old999"); err != nil {
		t.Fatal(err)
	}
	armAdvance(t, r, "old999", 5*time.Minute) // the update was requested 5 min ago

	// Tick 1: the update has landed (head merge1) but CI is still running.
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run 1: %v", err)
	}
	if adv, ok := readApprovalAdvance(r.store(1)); !ok || adv.seen != "merge1" {
		t.Fatalf("the first tick seeing the new head should latch it: %+v ok=%v", adv, ok)
	}
	if len(f.merged) != 0 {
		t.Fatal("must not merge while CI is pending")
	}

	// Tick 2, two hours later: CI is finally green.
	clock = clock.Add(2 * time.Hour)
	f.ciStatus["merge1"] = tracker.CIStatusSuccess
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run 2: %v", err)
	}
	if len(f.merged) != 1 || f.merged[0].SHA != "merge1" {
		t.Fatalf("slow CI must not void the approval: merged=%+v", f.merged)
	}
}

// A conflict-fix (healing) run after an approval does not carry the approval
// over: no advance marker is armed, so the healed head is not merged on the old
// approval — the run ends in the CI gate, and a CI pass on a review-wired repo
// sends it back through review (TestCIPassRoutesToReview).
func TestHealingRunAfterApprovalGoesBackThroughReview(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done", "automerge")
	r := reviewRunner(t, f)
	seedReadyPR(f, "7", "abc123", tracker.CIStatusSuccess, tracker.MergeableNo, "automerge")
	if err := r.store(1).Set(reviewApprovedKey, "review@2026-10-02T00:00:00Z pr=7 sha=abc123"); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(r.cloneDir(1), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/code-in-process") {
		t.Fatalf("the conflict should relaunch a healing run: %v", got)
	}
	if _, ok, _ := r.store(1).Get(reviewApprovalAdvanceKey); ok {
		t.Fatal("a healing run must not arm the approval carry-over")
	}

	// The healed head lands back at loop/code-done (say, by hand): the old
	// approval does not cover it.
	f.issues[1].Labels = toLabels([]string{"loop/code-done", "automerge"})
	seedReadyPR(f, "7", "healed1", tracker.CIStatusSuccess, tracker.MergeableYes, "automerge")
	_ = lock.Release(r.lockPath(1))
	_ = r.store(1).Delete(mergeFixActiveKey)
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(f.merged) != 0 {
		t.Fatalf("a healed head merged on the pre-heal approval: %+v", f.merged)
	}
}

// A new approval (via clearReviewState) drops a pending advance marker.
func TestClearReviewStateDropsAdvanceMarker(t *testing.T) {
	r := newRunner(t, newFake(), "")
	armAdvance(t, r, "abc", time.Minute)
	clearReviewState(r.store(1))
	if _, ok, _ := r.store(1).Get(reviewApprovalAdvanceKey); ok {
		t.Fatal("clearReviewState must drop the advance marker")
	}
}

// The BEHIND flow's forge-side branch update arms the marker for the approved
// head.
func TestUpdateBranchBehindArmsApprovalAdvance(t *testing.T) {
	r, f, merged := reviewGateCase(t, "review@2026-10-02T00:00:00Z pr=7 sha=abc123", func(f *fakeTracker, _ *Runner) {
		f.prDetails[7].MergeStateStatus = tracker.MergeStateBehind
	})
	if merged {
		t.Fatal("a BEHIND PR is updated, not merged")
	}
	if len(f.branchUpdates) != 1 {
		t.Fatalf("branch updates = %v, want one", f.branchUpdates)
	}
	if adv, ok := readApprovalAdvance(r.store(1)); !ok || adv.sha != "abc123" || adv.seen != "" {
		t.Fatalf("branch update did not arm the approval advance (%+v ok=%v)", adv, ok)
	}
}

// The merge is pinned to the head the tick decided on: when the forge's real
// head has moved on (the lookups lag), the merge is refused, nothing merges,
// and the issue is neither escalated nor errored — the next tick re-evaluates.
func TestAutoMergePinnedToDecidedHead(t *testing.T) {
	_, f, merged := reviewGateCase(t, "review@2026-10-02T00:00:00Z pr=7 sha=abc123", func(f *fakeTracker, _ *Runner) {
		f.liveHeadSHA = map[int]string{7: "unreviewed"}
	})
	if merged {
		t.Fatal("an unreviewed newer head must not be merged")
	}
	if got := labelsOf(f, 1); contains(got, SupervisorLabel) {
		t.Fatalf("a moved head must not escalate: %v", got)
	}
}

// A code-PR record from before the author check that names a stranger's PR is
// dropped instead of driving the CI gate.
func TestStrangerRecordedCodePRIsForgotten(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-ci-pending")
	f.prDetails[9] = &tracker.PRDetail{Number: 9, State: "open", Head: "issue-1-evil", Author: "mallory"}
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithCIGatePrompt()}
	if err := recordCodePR(r.store(1), 9, "https://fake.example/pr/9"); err != nil {
		t.Fatal(err)
	}
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if v, ok, _ := r.store(1).Get(codePRNumberKey); ok && v != "" {
		t.Fatalf("stranger's PR record kept: %q", v)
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
	if adv, ok := readApprovalAdvance(st); !ok || adv.sha != "abc" {
		t.Fatalf("advance marker = %+v (ok=%v), want sha abc", adv, ok)
	}
}

// A head that keeps "moving" (the lookup's head is stale every time, e.g. a
// Gitea fork PR whose SHA resolves from the wrong branch) must not stall the PR
// silently: after maxMergeHeadMoved consecutive misses the issue escalates.
func TestAutoMergeHeadMovedRepeatedlyEscalates(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done")
	seedReadyPR(f, "7", "stale", tracker.CIStatusSuccess, tracker.MergeableYes, "automerge")
	f.liveHeadSHA = map[int]string{7: "real"}
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithAutoMergePrompt()}
	for i := 1; i <= maxMergeHeadMoved; i++ {
		if err := r.Run(context.Background()); err != nil {
			t.Fatalf("Run %d: %v", i, err)
		}
		escalated := contains(labelsOf(f, 1), SupervisorLabel)
		if want := i == maxMergeHeadMoved; escalated != want {
			t.Fatalf("after %d miss(es): escalated=%v, want %v", i, escalated, want)
		}
	}
	if len(f.merged) != 0 {
		t.Fatalf("merged = %+v, want none", f.merged)
	}
}
