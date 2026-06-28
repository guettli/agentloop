package loop

import (
	"context"
	"testing"

	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/tracker"
)

// TestPollAutoMergeHonorsPriorityPRs verifies the issue #556 short-circuit:
// when PriorityPRs is set, the per-prompt pollAutoMerge pass only touches
// the issue whose recorded code PR matches the hint, ignoring the rest of
// the OutputLabel queue. A webhook for PR #7 must not trigger a forge
// fetch (or a merge call) for the second issue's PR #99.
func TestPollAutoMergeHonorsPriorityPRs(t *testing.T) {
	f := newFake()
	// Two ready-to-merge issues; the webhook only fires for the first.
	f.add(1, "guettli", "open", "loop/code-done")
	f.add(2, "guettli", "open", "loop/code-done")
	seedReadyPR(f, "7", "abc", tracker.CIStatusSuccess, tracker.MergeableYes, "automerge")
	// Second issue: a different PR with the automerge label too.
	f.prsByPrefix["issue-2-"] = &tracker.PR{
		Number: 99, Head: "issue-2-foo", HeadSHA: "def", HTMLURL: "https://fake.example/pr/99",
	}
	f.ciStatus["def"] = tracker.CIStatusSuccess
	f.prDetails[99] = &tracker.PRDetail{
		Number: 99, State: "open", Mergeability: tracker.MergeableYes,
		Head: "issue-2-foo", Base: "main", HTMLURL: "https://fake.example/pr/99",
		Labels: []string{"automerge"},
	}

	r := newRunner(t, f, "")
	r.Loop.Prompts = []*config.Prompt{codeWithAutoMergePrompt()}

	// Pre-seed each issue's recorded code PR so filterByPRHints can map
	// issue -> PR without first running a poll that calls recordCodePR.
	if err := r.store(1).Set(codePRNumberKey, "7"); err != nil {
		t.Fatal(err)
	}
	if err := r.store(2).Set(codePRNumberKey, "99"); err != nil {
		t.Fatal(err)
	}

	// Webhook says PR #7 is the one that changed.
	r.PriorityPRs = map[int]bool{7: true}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	// Only PR #7 should have been merged — PR #99 stays untouched even
	// though it would have qualified under a broad scan.
	if len(f.merged) != 1 || f.merged[0].Number != 7 {
		t.Fatalf("expected one MergePR call on #7, got %+v", f.merged)
	}
}
