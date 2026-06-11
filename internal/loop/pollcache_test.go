package loop

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	forges "github.com/git-pkgs/forge"

	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/tracker"
)

// TestPollCacheMemoisesReads asserts that repeated reads through the cache
// for the same key collapse to one underlying tracker call. This is the
// per-tick read-cache contract documented in pollcache.go.
func TestPollCacheMemoisesReads(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done")
	f.add(2, "guettli", "open", "loop/code-done")
	f.prsByPrefix["issue-1-"] = &tracker.PR{Number: 7, Head: "issue-1-foo", HeadSHA: "abc", HTMLURL: "u1"}
	f.prsByPrefix["issue-2-"] = &tracker.PR{Number: 8, Head: "issue-2-foo", HeadSHA: "def", HTMLURL: "u2"}
	f.ciStatus["abc"] = tracker.CIStatusSuccess
	f.ciStatus["def"] = tracker.CIStatusSuccess
	f.prDetails[7] = &tracker.PRDetail{Number: 7, State: "open", Mergeability: tracker.MergeableYes, Head: "issue-1-foo", Base: "main"}
	f.prDetails[8] = &tracker.PRDetail{Number: 8, State: "open", Mergeability: tracker.MergeableYes, Head: "issue-2-foo", Base: "main"}
	f.prComments[7] = []forges.Comment{{ID: 1}}
	f.prComments[8] = []forges.Comment{{ID: 1}}

	c := newPollCache(f)
	ctx := context.Background()

	for i := 0; i < 5; i++ {
		if _, err := c.ListIssuesByLabel(ctx, "loop/code-done", false); err != nil {
			t.Fatalf("ListIssuesByLabel: %v", err)
		}
	}
	if f.listIssuesByLabelCalls["loop/code-done"] != 1 {
		t.Errorf("ListIssuesByLabel: %d underlying calls, want 1", f.listIssuesByLabelCalls["loop/code-done"])
	}

	for i := 0; i < 5; i++ {
		if _, err := c.FindPRByBranchPrefix(ctx, "issue-1-"); err != nil {
			t.Fatalf("FindPRByBranchPrefix: %v", err)
		}
	}
	for i := 0; i < 5; i++ {
		if _, err := c.FindPRByBranchPrefix(ctx, "issue-2-"); err != nil {
			t.Fatalf("FindPRByBranchPrefix: %v", err)
		}
	}
	if f.findPRByBranchPrefixCalls != 2 {
		t.Errorf("FindPRByBranchPrefix: %d underlying calls, want 2 (one per unique prefix)", f.findPRByBranchPrefixCalls)
	}

	for i := 0; i < 5; i++ {
		if _, err := c.GetCIStatus(ctx, "issue-1-foo", "abc"); err != nil {
			t.Fatalf("GetCIStatus: %v", err)
		}
	}
	if f.getCIStatusCalls != 1 {
		t.Errorf("GetCIStatus: %d underlying calls, want 1", f.getCIStatusCalls)
	}

	for i := 0; i < 5; i++ {
		if _, err := c.GetPR(ctx, 7); err != nil {
			t.Fatalf("GetPR: %v", err)
		}
	}
	if f.getPRCalls != 1 {
		t.Errorf("GetPR: %d underlying calls, want 1", f.getPRCalls)
	}

	for i := 0; i < 5; i++ {
		if _, err := c.ListPRComments(ctx, 7); err != nil {
			t.Fatalf("ListPRComments: %v", err)
		}
	}
	if f.listPRCommentsCalls != 1 {
		t.Errorf("ListPRComments: %d underlying calls, want 1", f.listPRCommentsCalls)
	}
}

// TestPollCacheSetLabelsInvalidatesIssueLists asserts that a SetLabels call
// drops every cached ListIssuesByLabel entry — the next read for any label
// must see the post-move state. This preserves the correctness contract
// when pollPRFeedback moves an issue out of OutputLabel before
// pollAutoMerge queries the same label (issue #299).
func TestPollCacheSetLabelsInvalidatesIssueLists(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done")

	c := newPollCache(f)
	ctx := context.Background()

	if _, err := c.ListIssuesByLabel(ctx, "loop/code-done", false); err != nil {
		t.Fatalf("ListIssuesByLabel #1: %v", err)
	}
	if _, err := c.ListIssuesByLabel(ctx, "loop/code-done", false); err != nil {
		t.Fatalf("ListIssuesByLabel #2: %v", err)
	}
	if got := f.listIssuesByLabelCalls["loop/code-done"]; got != 1 {
		t.Fatalf("pre-write: ListIssuesByLabel underlying calls = %d, want 1", got)
	}

	if err := c.SetLabels(ctx, 1, []string{"loop/code-in-process"}); err != nil {
		t.Fatalf("SetLabels: %v", err)
	}

	// After invalidation, a subsequent read re-fetches and reflects the move.
	got, err := c.ListIssuesByLabel(ctx, "loop/code-done", false)
	if err != nil {
		t.Fatalf("ListIssuesByLabel post-write: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("post-write list = %d issues, want 0 (issue 1 moved out of loop/code-done)", len(got))
	}
	if calls := f.listIssuesByLabelCalls["loop/code-done"]; calls != 2 {
		t.Errorf("post-write: ListIssuesByLabel underlying calls = %d, want 2", calls)
	}
}

// TestPollCacheSharesListIssuesAcrossPolls is the headline regression for
// issue #299: pollPRFeedback and pollAutoMerge both query the same
// OutputLabel within one tick, and the cache must collapse those reads.
// Without the cache, ListIssuesByLabel("loop/code-done") would be called
// twice; with the cache (and no writes that invalidate it), it is called
// exactly once.
func TestPollCacheSharesListIssuesAcrossPolls(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done")
	// No PR for issue 1 — both polls see it but do nothing, leaving the
	// shared listing as the only forge interaction worth counting.

	p := codeWithAutoMergePrompt()
	p.MaxPRFeedback = 5 // turn on pollPRFeedback

	r := newRunner(t, f, "")
	r.Loop.Prompts = []*config.Prompt{p}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := f.listIssuesByLabelCalls["loop/code-done"]; got != 1 {
		t.Errorf("ListIssuesByLabel(loop/code-done) called %d times, want 1 (shared by pollPRFeedback and pollAutoMerge via the cache)", got)
	}
}

// TestPollCacheSharesFindPRAcrossPolls asserts FindPRByBranchPrefix for one
// issue's branch prefix is shared between the three poll passes — each
// prefix is resolved at most once per tick.
func TestPollCacheSharesFindPRAcrossPolls(t *testing.T) {
	f := newFake()
	// Issue in CIGateLabel so pollCIGates hits it.
	f.add(1, "guettli", "open", "loop/code-ci-pending")
	// And another in OutputLabel so pollPRFeedback and pollAutoMerge hit it.
	f.add(2, "guettli", "open", "loop/code-done")
	f.prsByPrefix["issue-1-"] = &tracker.PR{Number: 7, Head: "issue-1-foo", HeadSHA: "abc"}
	f.prsByPrefix["issue-2-"] = &tracker.PR{Number: 8, Head: "issue-2-foo", HeadSHA: "def"}
	f.ciStatus["abc"] = tracker.CIStatusPending // keep issue 1 parked
	f.ciStatus["def"] = tracker.CIStatusPending
	f.prDetails[8] = &tracker.PRDetail{Number: 8, State: "open", Mergeability: tracker.MergeableYes, Head: "issue-2-foo", Base: "main"}

	p := codeWithAutoMergePrompt()
	p.MaxPRFeedback = 5

	r := newRunner(t, f, "")
	r.Loop.Prompts = []*config.Prompt{p}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if f.findPRByBranchPrefixCalls != 2 {
		t.Errorf("FindPRByBranchPrefix called %d times, want 2 (one per unique prefix across all three polls)", f.findPRByBranchPrefixCalls)
	}
}

// TestPollCacheCollapsesConcurrentReads exercises the per-key sync.Once
// path: two goroutines asking for the same key concurrently must result
// in one underlying call. Sanity-checks the concurrency contract the
// bounded parallel poll fan-out relies on.
func TestPollCacheCollapsesConcurrentReads(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done")

	c := newPollCache(f)
	ctx := context.Background()

	const N = 16
	var wg sync.WaitGroup
	var errCount atomic.Int32
	for i := 0; i < N; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := c.ListIssuesByLabel(ctx, "loop/code-done", false); err != nil {
				errCount.Add(1)
			}
		}()
	}
	wg.Wait()
	if errCount.Load() != 0 {
		t.Fatalf("%d concurrent callers errored", errCount.Load())
	}
	if got := f.listIssuesByLabelCalls["loop/code-done"]; got != 1 {
		t.Errorf("concurrent ListIssuesByLabel: %d underlying calls, want 1", got)
	}
}

// TestPollCacheWritesPassthrough makes sure the write methods reach the
// inner tracker even though they go through the cache wrapper. Reading
// through the cache must reflect the write on a re-fetch; the cache's
// invalidation policy is covered by TestPollCacheSetLabelsInvalidatesIssueLists.
func TestPollCacheWritesPassthrough(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done")

	c := newPollCache(f)
	ctx := context.Background()

	if err := c.CreateComment(ctx, 1, "hello"); err != nil {
		t.Fatalf("CreateComment: %v", err)
	}
	if got := f.comments[1]; len(got) != 1 || got[0] != "hello" {
		t.Errorf("CreateComment passthrough: comments = %v", got)
	}
	if err := c.SetLabels(ctx, 1, []string{"new-label"}); err != nil {
		t.Fatalf("SetLabels: %v", err)
	}
	if got := labelNames(*f.issues[1]); len(got) != 1 || got[0] != "new-label" {
		t.Errorf("SetLabels passthrough: labels = %v", got)
	}
}

// TestPollCacheUnderlyingErrorCached confirms that an error from the inner
// tracker is also memoised — the next caller for the same key sees the
// same error without re-hitting the underlying call. This makes the
// rate-limit short-circuit deterministic (one observation per tick).
func TestPollCacheUnderlyingErrorCached(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done")
	sentinel := errors.New("boom")
	f.prefixErr["issue-1-"] = sentinel

	c := newPollCache(f)
	ctx := context.Background()

	for i := 0; i < 3; i++ {
		_, err := c.FindPRByBranchPrefix(ctx, "issue-1-")
		if !errors.Is(err, sentinel) {
			t.Fatalf("call %d: err = %v, want sentinel", i, err)
		}
	}
	if f.findPRByBranchPrefixCalls != 1 {
		t.Errorf("FindPRByBranchPrefix underlying calls = %d, want 1 (error must be memoised too)", f.findPRByBranchPrefixCalls)
	}
}
