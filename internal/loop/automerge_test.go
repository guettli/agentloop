package loop

import (
	"context"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	gogithub "github.com/google/go-github/v82/github"

	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/lock"
	"github.com/guettli/agentloop/internal/tracker"
)

// codeWithAutoMergePrompt is codeWithCIGatePrompt with the auto-merge feature
// turned on. Tests use this to exercise pollAutoMerge from the OutputLabel
// state with the same defaults a user-facing prompt would carry.
func codeWithAutoMergePrompt() *config.Prompt {
	p := codeWithCIGatePrompt()
	p.AutoMergeLabel = config.DefaultAutoMergeLabel
	p.WaitingForReviewLabel = config.DefaultWaitingForReviewLabel
	p.MergeMethod = config.DefaultMergeMethod
	p.MaxConflictFixes = config.DefaultMaxConflictFixes
	return p
}

// seedReadyPR registers a PR-detail fixture on the fake tracker for an
// OutputLabel issue: CI green, mergeable, no waiting-for-review yet.
// Tests then mutate detail.Labels (e.g. add "automerge") to drive the flow.
func seedReadyPR(f *fakeTracker, prNumber, headSHA, ciStatus string, mergeability tracker.Mergeability, labels ...string) *tracker.PRDetail {
	if labels == nil {
		labels = []string{}
	}
	f.prsByPrefix["issue-1-"] = &tracker.PR{
		Number: 7, Head: "issue-1-foo", HeadSHA: headSHA, HTMLURL: "https://fake.example/pr/7",
	}
	f.ciStatus[headSHA] = ciStatus
	d := &tracker.PRDetail{
		Number:       7,
		State:        "open",
		Mergeability: mergeability,
		Head:         "issue-1-foo",
		Base:         "main",
		HTMLURL:      "https://fake.example/pr/7",
		Labels:       append([]string(nil), labels...),
	}
	f.prDetails[7] = d
	_ = prNumber // kept for future fixtures with non-default PR numbers
	return d
}

// TestAutoMergePrefetchAvoidsPerPRCalls (issue #557): when pollAutoMerge
// resolves an OutputLabel scan against a tracker that implements
// BatchPRStatus, the per-issue handlers consume the prefetched view
// instead of falling back to GetPR + GetCIStatus. The fake's BatchPRStatus
// is stitched together from the same fixtures the per-PR primitives use,
// so the merge decision must remain bit-identical to the existing tests
// while the per-PR call counts drop to zero.
func TestAutoMergePrefetchAvoidsPerPRCalls(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done")
	f.add(2, "guettli", "open", "loop/code-done")
	// Two ready-to-merge PRs on the same prompt: one mergeable + auto-merge
	// opted-in (so MergePR fires), the other still CI-pending (so the auto-
	// merge tick stops short of any write — isolates the prefetch behaviour
	// from the rest of the flow).
	seedReadyPR(f, "7", "sha-1", tracker.CIStatusSuccess, tracker.MergeableYes, "automerge")
	// Bypass seedReadyPR for the second issue so we can keep both fixtures
	// active without colliding on prsByPrefix["issue-1-"].
	f.prsByPrefix["issue-2-"] = &tracker.PR{
		Number: 8, Head: "issue-2-foo", HeadSHA: "sha-2", HTMLURL: "https://fake.example/pr/8",
	}
	f.ciStatus["sha-2"] = tracker.CIStatusPending
	f.prDetails[8] = &tracker.PRDetail{
		Number:       8,
		State:        "open",
		Mergeability: tracker.MergeableYes,
		Head:         "issue-2-foo",
		Base:         "main",
		HTMLURL:      "https://fake.example/pr/8",
	}

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithAutoMergePrompt()}
	// Per-issue meta drives the prefetch — without a recorded code-PR
	// number the batch path has nothing to collect for this issue.
	if err := r.store(1).Set(codePRNumberKey, "7"); err != nil {
		t.Fatal(err)
	}
	if err := r.store(2).Set(codePRNumberKey, "8"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	// Behaviour: PR #7 still merged via the auto-merge path; PR #8 left
	// alone because CI is pending. The prefetch must not alter the
	// decision.
	if len(f.merged) != 1 || f.merged[0].Number != 7 {
		t.Fatalf("expected one MergePR call on #7, got %+v", f.merged)
	}
	// Exactly one batch call per pollAutoMerge invocation, and per-PR
	// GetPR / GetCIStatus must not be invoked from the auto-merge path.
	if f.batchPRStatusCalls < 1 {
		t.Fatalf("BatchPRStatus calls = %d, want >= 1 (prefetch must have fired)", f.batchPRStatusCalls)
	}
	if f.getPRCalls != 0 {
		t.Errorf("GetPR calls = %d, want 0 (prefetched view should serve every issue in the scan)", f.getPRCalls)
	}
	if f.getCIStatusCalls != 0 {
		t.Errorf("GetCIStatus calls = %d, want 0 (prefetched view should serve every issue in the scan)", f.getCIStatusCalls)
	}
}

// TestAutoMergePrefetchFallbackOnBatchError: when BatchPRStatus errors
// (transient forge hiccup, non-GitHub backend that has no batching path,
// schema drift) the per-issue handlers fall through to the existing per-PR
// GetPR + GetCIStatus pair so the scan still makes forward progress. The
// merge decision must remain identical to the no-prefetch behaviour.
func TestAutoMergePrefetchFallbackOnBatchError(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done")
	seedReadyPR(f, "7", "sha-1", tracker.CIStatusSuccess, tracker.MergeableYes, "automerge")
	// Force BatchPRStatus to fail so the prefetch path returns nil; the per-
	// issue handlers must then fall back to GetPR + GetCIStatus.
	f.batchPRStatusErr = errBatchUnavailable

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithAutoMergePrompt()}
	if err := r.store(1).Set(codePRNumberKey, "7"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(f.merged) != 1 || f.merged[0].Number != 7 {
		t.Fatalf("merge decision must survive a failed prefetch, got %+v", f.merged)
	}
	if f.getPRCalls == 0 {
		t.Errorf("expected fallback to call GetPR, but it was not invoked")
	}
	if f.getCIStatusCalls == 0 {
		t.Errorf("expected fallback to call GetCIStatus, but it was not invoked")
	}
}

// errBatchUnavailable models an opaque transport / non-GitHub error so the
// prefetch fallback path can be exercised without depending on a typed
// rate-limit shape (those go through a different code path that surfaces a
// rate-limit hint to the operator).
var errBatchUnavailable = errBatchUnavailableSentinel{}

type errBatchUnavailableSentinel struct{}

func (errBatchUnavailableSentinel) Error() string { return "batch unavailable (test)" }

// TestAutoMergeMergesWhenLabelPresent: the per-PR "automerge" marker plus
// CI-green + mergeable triggers the loop to call MergePR with the configured
// method.
func TestAutoMergeMergesWhenLabelPresent(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done")
	seedReadyPR(f, "7", "abc", tracker.CIStatusSuccess, tracker.MergeableYes, "automerge")

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithAutoMergePrompt()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(f.merged) != 1 || f.merged[0].Number != 7 {
		t.Fatalf("expected one MergePR call on #7, got %+v", f.merged)
	}
	if f.merged[0].Method != config.DefaultMergeMethod {
		t.Errorf("merge method = %q, want %q", f.merged[0].Method, config.DefaultMergeMethod)
	}
	// agentloop closes the issue itself once the PR merged, and the closing
	// comment links the PR (it does not rely on a "Closes #N" linkage).
	if len(f.closed) != 1 || f.closed[0] != 1 {
		t.Fatalf("expected issue #1 to be closed, got %+v", f.closed)
	}
	if got := f.comments[1]; len(got) == 0 || !strings.Contains(got[len(got)-1], "https://fake.example/pr/7") {
		t.Errorf("closing comment should link the PR, got %v", got)
	}
}

// TestAutoMergeClosesAlreadyMergedIssue: a PR merged out-of-band (e.g. by a
// human) whose issue is still open gets closed by agentloop on the next tick,
// with a PR-linking comment — no "Closes #N" linkage required. This exercises
// the rare window where the forge still lists the merged PR in the open sweep
// (real forges close a PR the moment it merges, so this is defensive coverage
// alongside TestAutoMergeSafetyNetClosesIssueWhenPRMergedAndBranchGone).
func TestAutoMergeClosesAlreadyMergedIssue(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done")
	d := seedReadyPR(f, "7", "abc", tracker.CIStatusSuccess, tracker.MergeableYes)
	d.Merged = true
	d.State = "merged"

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithAutoMergePrompt()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(f.merged) != 0 {
		t.Errorf("already-merged PR must not be merged again, got %+v", f.merged)
	}
	if len(f.closed) != 1 || f.closed[0] != 1 {
		t.Fatalf("expected issue #1 to be closed, got %+v", f.closed)
	}
	if got := f.comments[1]; len(got) == 0 || !strings.Contains(got[len(got)-1], "https://fake.example/pr/7") {
		t.Errorf("closing comment should link the PR, got %v", got)
	}
	// Idempotent: a second tick (issue now closed) neither re-closes nor re-comments.
	commentsAfterFirst := len(f.comments[1])
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("second Run: %v", err)
	}
	if len(f.closed) != 1 {
		t.Errorf("issue should not be closed twice, got %+v", f.closed)
	}
	if len(f.comments[1]) != commentsAfterFirst {
		t.Errorf("closed issue should not be re-commented, got %v", f.comments[1])
	}
}

// TestAutoMergeSafetyNetClosesIssueWhenPRMergedAndBranchGone (issue #893): a
// code PR merged out-of-band drops out of the open-PR sweep the moment it
// merges (and its head branch is often deleted), so FindPRByBranchPrefix
// returns nil. With the safety net wired in, pollAutoMergeOne consults
// FindMergedPRByBranchPrefix and closes the stranded still-open issue.
func TestAutoMergeSafetyNetClosesIssueWhenPRMergedAndBranchGone(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done")
	// No entry in prsByPrefix: the merged PR is no longer among open PRs.
	f.mergedPRsByPrefix["issue-1-"] = &tracker.PR{
		Number:  7,
		Head:    "issue-1-foo",
		HTMLURL: "https://fake.example/pr/7",
	}
	f.prDetails[7] = &tracker.PRDetail{
		Number:  7,
		State:   "merged",
		Merged:  true,
		Head:    "issue-1-foo",
		Base:    "main",
		HTMLURL: "https://fake.example/pr/7",
	}

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithAutoMergePrompt()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(f.merged) != 0 {
		t.Errorf("already-merged PR must not be merged again, got %+v", f.merged)
	}
	if len(f.closed) != 1 || f.closed[0] != 1 {
		t.Fatalf("expected issue #1 to be closed, got %+v", f.closed)
	}
	if got := f.comments[1]; len(got) == 0 || !strings.Contains(got[len(got)-1], "https://fake.example/pr/7") {
		t.Errorf("closing comment should link the PR, got %v", got)
	}
	// Second tick: issue is now closed, the OutputLabel rescan still visits it
	// (openOnly=false) but pollAutoMergeOne short-circuits before the merged
	// lookup because issue.State != "open".
	callsBefore := f.findMergedPRCalls
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("second Run: %v", err)
	}
	if len(f.closed) != 1 {
		t.Errorf("issue should not be closed twice, got %+v", f.closed)
	}
	if f.findMergedPRCalls != callsBefore {
		t.Errorf("merged-PR lookup should not fire once the issue is closed, got %d new calls", f.findMergedPRCalls-callsBefore)
	}
}

// TestAutoMergeSafetyNetIgnoresPRClosedWithoutMerge (issue #893): a PR closed
// without merging is out of scope — the human closed it deliberately. The
// merged-PR lookup returns nil, the issue stays open, and no comment is
// posted.
func TestAutoMergeSafetyNetIgnoresPRClosedWithoutMerge(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done")
	// No open PR, and no merged PR either: mergedPRsByPrefix is empty.

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithAutoMergePrompt()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(f.closed) != 0 {
		t.Errorf("issue must stay open when no merged PR exists, got closed=%+v", f.closed)
	}
	if len(f.comments[1]) != 0 {
		t.Errorf("no comment expected, got %v", f.comments[1])
	}
	// The safety net was consulted (issue is open, no open PR): one call.
	if f.findMergedPRCalls != 1 {
		t.Errorf("expected exactly one FindMergedPRByBranchPrefix call, got %d", f.findMergedPRCalls)
	}
}

// TestAutoMergeSafetyNetSkipsWhenOpenPRExists (issue #893): the safety net is
// only consulted when the open-PR sweep returns nil. As long as an open PR
// still matches the issue's branch prefix, the merged-PR lookup is skipped
// entirely — the existing per-PR path handles the merge decision.
func TestAutoMergeSafetyNetSkipsWhenOpenPRExists(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done")
	seedReadyPR(f, "7", "abc", tracker.CIStatusSuccess, tracker.MergeableYes)
	// A stale merged PR under the same prefix would be a landmine if the
	// safety-net lookup were consulted unconditionally.
	f.mergedPRsByPrefix["issue-1-"] = &tracker.PR{
		Number: 99, Head: "issue-1-earlier", HTMLURL: "https://fake.example/pr/99",
	}

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithAutoMergePrompt()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if f.findMergedPRCalls != 0 {
		t.Errorf("merged-PR lookup should not fire while an open PR still matches, got %d calls", f.findMergedPRCalls)
	}
	if len(f.closed) != 0 {
		t.Errorf("no automerge marker: PR stays waiting-for-review, issue must not be closed; got closed=%+v", f.closed)
	}
}

// TestAutoMergeMergesWhenIssueHasLabel: the "automerge" marker on the ISSUE
// (not the PR) plus CI-green + mergeable also triggers the merge, so an operator
// can opt an issue in once, up front, and have it carry through the loop/* state
// machine to the eventual code PR.
func TestAutoMergeMergesWhenIssueHasLabel(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done", "automerge")
	seedReadyPR(f, "7", "abc", tracker.CIStatusSuccess, tracker.MergeableYes) // PR carries NO automerge label

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithAutoMergePrompt()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(f.merged) != 1 || f.merged[0].Number != 7 {
		t.Fatalf("expected MergePR on #7 from issue-level automerge, got %+v", f.merged)
	}
}

// TestAutoMergeSyncsIssueLabelOntoPR: when the issue carries the "automerge"
// marker but the PR does not, the loop copies it onto the PR so the marker is
// visible and canonical there. Uses a CI-pending PR so the tick stops before
// the merge decision, isolating the label sync from the merge.
func TestAutoMergeSyncsIssueLabelOntoPR(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done", "automerge")
	d := seedReadyPR(f, "7", "abc", tracker.CIStatusPending, tracker.MergeableYes) // PR carries NO automerge label; CI pending

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithAutoMergePrompt()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(f.merged) != 0 {
		t.Fatalf("CI-pending PR must not be merged, got %+v", f.merged)
	}
	if !slices.Contains(d.Labels, "automerge") {
		t.Fatalf("expected the PR to gain the automerge label from the issue, got %v", d.Labels)
	}
}

// TestAutoMergeReviewModeSetsWaitingForReview: a CI-green, mergeable PR with
// no "automerge" marker stays at loop/code-done and gains the
// waiting-for-review label so the human reviewer knows it is their turn.
func TestAutoMergeReviewModeSetsWaitingForReview(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done")
	d := seedReadyPR(f, "7", "abc", tracker.CIStatusSuccess, tracker.MergeableYes)

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithAutoMergePrompt()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(f.merged) != 0 {
		t.Fatalf("review mode must not merge, got %+v", f.merged)
	}
	if !contains(d.Labels, config.DefaultWaitingForReviewLabel) {
		t.Fatalf("expected %q on PR labels, got %v", config.DefaultWaitingForReviewLabel, d.Labels)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/code-done") {
		t.Fatalf("issue should remain at loop/code-done, got %v", got)
	}
}

// TestAutoMergeMergeableYesResetsConflictFixBudget: when pollAutoMerge
// observes a PR as MergeableYes, any previously-burned conflict-fix attempts
// are cleared so the next conflict caused by a later base-branch advance gets
// its own fresh MaxConflictFixes budget instead of inheriting the lifetime
// count of the previous conflict (issue #524). Without this reset a PR that
// merges through several base advances exhausts the budget and is escalated
// to NeedSupervisor even though each individual conflict was resolved.
func TestAutoMergeMergeableYesResetsConflictFixBudget(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done")
	seedReadyPR(f, "7", "abc", tracker.CIStatusSuccess, tracker.MergeableYes)

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithAutoMergePrompt()}

	// Two prior conflict-fix attempts (out of the default 3) have already
	// been burned by an earlier base-advance conflict; the agent resolved
	// that conflict, the PR is mergeable again, and a later base advance
	// must NOT find this counter sitting at 2.
	if err := r.store(1).Set(conflictFixAttemptsKey, "2"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if v, ok, _ := r.store(1).Get(conflictFixAttemptsKey); ok && v != "" && v != "0" {
		t.Fatalf("conflictFixAttempts should be cleared on MergeableYes, got %q", v)
	}
}

// TestAutoMergeReviewModeClearsWaitingWhenCIBreaks: a stale
// waiting-for-review label is removed as soon as the loop re-engages to heal
// a failing CI on a done PR.
func TestAutoMergeReviewModeClearsWaitingWhenCIBreaks(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done")
	d := seedReadyPR(f, "7", "abc", tracker.CIStatusFailure, tracker.MergeableYes, config.DefaultWaitingForReviewLabel)

	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	r.Repo.Prompts = []*config.Prompt{codeWithAutoMergePrompt()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if contains(d.Labels, config.DefaultWaitingForReviewLabel) {
		t.Fatalf("waiting-for-review label should be cleared when the loop re-engages, got %v", d.Labels)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/code-in-process") {
		t.Fatalf("CI failure should relaunch into in-process, got %v", got)
	}
	if v, ok, _ := r.store(1).Get(ciFixAttemptsKey); !ok || v != "1" {
		t.Fatalf("ciFixAttempts = (%q, %v), want (\"1\", true)", v, ok)
	}
}

// TestAutoMergeReviewModeWaitsOnUnknownMergeability: a CI-green PR whose
// mergeability the forge has not yet computed (GitHub returns null/UNKNOWN
// while it runs the calculation in the background) is left alone — no
// session relaunch, no waiting-for-review write, no conflict-fix attempt.
// The loop re-polls on the next tick.
func TestAutoMergeReviewModeWaitsOnUnknownMergeability(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done")
	d := seedReadyPR(f, "7", "abc", tracker.CIStatusSuccess, tracker.MergeableUnknown)

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithAutoMergePrompt()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(f.merged) != 0 {
		t.Fatalf("unknown mergeability must not merge, got %+v", f.merged)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/code-done") {
		t.Fatalf("issue should remain at loop/code-done while waiting for mergeability, got %v", got)
	}
	if contains(d.Labels, config.DefaultWaitingForReviewLabel) {
		t.Fatalf("waiting-for-review must not be set on unknown mergeability, got %v", d.Labels)
	}
	if v, ok, _ := r.store(1).Get(conflictFixAttemptsKey); ok && v != "" && v != "0" {
		t.Fatalf("conflictFixAttempts must not be bumped on unknown mergeability, got %q", v)
	}
	for _, c := range f.comments[1] {
		if strings.Contains(c, "merge conflict") || strings.Contains(c, "conflict-fix") {
			t.Fatalf("no conflict-fix comment should be posted on unknown mergeability, got %q", c)
		}
	}
}

// TestAutoMergeReviewModeHealsConflict: a MergeableNo PR (conflict with base)
// in review mode relaunches the agent under the conflict-fix budget and
// re-engages into InProcessLabel.
func TestAutoMergeReviewModeHealsConflict(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done")
	seedReadyPR(f, "7", "abc", tracker.CIStatusSuccess, tracker.MergeableNo)

	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	r.Repo.Prompts = []*config.Prompt{codeWithAutoMergePrompt()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(f.merged) != 0 {
		t.Fatalf("conflict must not merge, got %+v", f.merged)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/code-in-process") {
		t.Fatalf("conflict should relaunch into in-process, got %v", got)
	}
	if v, ok, _ := r.store(1).Get(conflictFixAttemptsKey); !ok || v != "1" {
		t.Fatalf("conflictFixAttempts = (%q, %v), want (\"1\", true)", v, ok)
	}
	if v, ok, _ := r.store(1).Get(ciFixAttemptsKey); ok && v != "" && v != "0" {
		t.Fatalf("ciFixAttempts must not be touched on a conflict, got %q", v)
	}
	// The conflict-fix comment is the second posted (the first is
	// pollPRFeedback's nothing-to-do path, but here only the relaunch comment
	// is posted) — assert it contains the expected hint.
	found := false
	for _, c := range f.comments[1] {
		if strings.Contains(c, "merge conflict") || strings.Contains(c, "conflict-fix") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected a conflict-fix comment, got %v", f.comments[1])
	}
}

// TestAutoMergeUpdatesBranchWhenBehind (issue #970): a CI-green, mergeable PR
// that is BEHIND its base cannot be merged under a strict required-status-checks
// ruleset — the merge would 405 every tick with no progress. Instead the loop
// updates the PR branch (forge-side) and leaves the issue at loop/code-done so
// the next tick re-polls CI on the refreshed head and merges then.
func TestAutoMergeUpdatesBranchWhenBehind(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done", "automerge")
	d := seedReadyPR(f, "7", "abc", tracker.CIStatusSuccess, tracker.MergeableYes)
	d.MergeStateStatus = tracker.MergeStateBehind

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithAutoMergePrompt()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(f.merged) != 0 {
		t.Fatalf("a BEHIND PR must not be merged, got %+v", f.merged)
	}
	if len(f.branchUpdates) != 1 || f.branchUpdates[0] != 7 {
		t.Fatalf("expected UpdatePRBranch on #7, got %v", f.branchUpdates)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/code-done") {
		t.Fatalf("issue should stay at loop/code-done while the branch updates, got %v", got)
	}
	found := false
	for _, c := range f.comments[1] {
		if strings.Contains(c, "behind") && strings.Contains(c, "updated its branch") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected a branch-updated comment, got %v", f.comments[1])
	}
}

// TestAutoMergeBehindFallsBackToAgentWhenUpdateUnsupported (issue #970): when
// the forge has no update-branch endpoint (ErrUpdateBranchUnsupported), the
// behind-base heal falls back to the agent merge-base-in path — the same
// resume the definite-conflict case uses — moving the issue to in-process and
// spending a conflict-fix attempt, instead of retrying a doomed merge.
func TestAutoMergeBehindFallsBackToAgentWhenUpdateUnsupported(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done", "automerge")
	d := seedReadyPR(f, "7", "abc", tracker.CIStatusSuccess, tracker.MergeableYes)
	d.MergeStateStatus = tracker.MergeStateBehind
	f.branchUpdateErr[7] = tracker.ErrUpdateBranchUnsupported

	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	r.Repo.Prompts = []*config.Prompt{codeWithAutoMergePrompt()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(f.merged) != 0 {
		t.Fatalf("a BEHIND PR must not be merged, got %+v", f.merged)
	}
	if len(f.branchUpdates) != 0 {
		t.Fatalf("update-branch was unsupported; no successful update expected, got %v", f.branchUpdates)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/code-in-process") {
		t.Fatalf("update-branch unsupported should resume the agent (in-process), got %v", got)
	}
	if v, ok, _ := r.store(1).Get(conflictFixAttemptsKey); !ok || v != "1" {
		t.Fatalf("conflictFixAttempts = (%q, %v), want (\"1\", true)", v, ok)
	}
}

// TestAutoMergeRuleViolationWaitsForHuman (issue #970): a merge the forge
// rejects with a 405 branch-protection rule violation is terminal-for-now, not
// a retryable error. The loop records the block (keyed on head SHA), flags the
// PR for human review, and — crucially — does NOT surface a tick error or
// re-comment on every subsequent tick while the head is unchanged.
func TestAutoMergeRuleViolationWaitsForHuman(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done", "automerge")
	d := seedReadyPR(f, "7", "abc", tracker.CIStatusSuccess, tracker.MergeableYes)
	f.mergeErr[7] = &gogithub.ErrorResponse{
		Response: &http.Response{StatusCode: http.StatusMethodNotAllowed},
		Message:  "Repository rule violations found",
	}

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithAutoMergePrompt()}

	// Tick 1: attempt the merge, hit the 405, record the block and flag for
	// review — with no tick error (88 identical ERRORs in 3h was the bug).
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run (tick 1) must not surface an error: %v", err)
	}
	if len(f.merged) != 0 {
		t.Fatalf("rule-blocked PR must not record a merge, got %+v", f.merged)
	}
	if !contains(d.Labels, config.DefaultWaitingForReviewLabel) {
		t.Fatalf("expected waiting-for-review after a rule violation, got %v", d.Labels)
	}
	if v, ok, _ := r.store(1).Get(mergeBlockedSHAKey); !ok || v != "abc" {
		t.Fatalf("mergeBlockedSHA = (%q, %v), want (\"abc\", true)", v, ok)
	}
	blockComments := 0
	for _, c := range f.comments[1] {
		if strings.Contains(c, "rule violation") {
			blockComments++
		}
	}
	if blockComments != 1 {
		t.Fatalf("expected exactly one rule-violation comment on tick 1, got %d: %v", blockComments, f.comments[1])
	}

	// Tick 2, same head SHA: skip the doomed re-merge entirely, no new comment.
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run (tick 2): %v", err)
	}
	blockComments = 0
	for _, c := range f.comments[1] {
		if strings.Contains(c, "rule violation") {
			blockComments++
		}
	}
	if blockComments != 1 {
		t.Fatalf("a still-blocked PR must not re-comment every tick, got %d: %v", blockComments, f.comments[1])
	}
}

// TestAutoMergeConflictBudgetEscalates: when the conflict-fix budget is
// already at the configured cap, the next conflict observation moves the
// issue to NeedSupervisor instead of relaunching.
func TestAutoMergeConflictBudgetEscalates(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done")
	seedReadyPR(f, "7", "abc", tracker.CIStatusSuccess, tracker.MergeableNo)

	r := newRunner(t, f, "")
	p := codeWithAutoMergePrompt()
	p.MaxConflictFixes = 2
	r.Repo.Prompts = []*config.Prompt{p}

	if err := r.store(1).Set(conflictFixAttemptsKey, "2"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, SupervisorLabel) {
		t.Fatalf("exhausted conflict-fix budget should escalate, got %v", got)
	}
	if len(f.comments[1]) == 0 || !strings.Contains(f.comments[1][0], "budget exhausted") {
		t.Fatalf("expected a budget-exhausted comment, got %v", f.comments[1])
	}
}

// TestAutoMergeMergedPRIsTerminal: a PR whose tracker reports Merged is
// treated as a no-op (the "Closes #N" linkage closes the issue) and any
// stale waiting-for-review marker is cleared from the PR.
func TestAutoMergeMergedPRIsTerminal(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done")
	d := seedReadyPR(f, "7", "abc", tracker.CIStatusSuccess, tracker.MergeableYes, config.DefaultWaitingForReviewLabel)
	d.Merged = true
	d.State = "merged"

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithAutoMergePrompt()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(f.merged) != 0 {
		t.Fatalf("already-merged PR must not be merged again, got %+v", f.merged)
	}
	if contains(d.Labels, config.DefaultWaitingForReviewLabel) {
		t.Fatalf("waiting-for-review should be cleared on a merged PR, got %v", d.Labels)
	}
}

// TestAutoMergeDisabledWhenLabelUnset: pollAutoMerge does not run for a
// prompt without AutoMergeLabel, so a PR that would otherwise be merged is
// left alone.
func TestAutoMergeDisabledWhenLabelUnset(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done")
	seedReadyPR(f, "7", "abc", tracker.CIStatusSuccess, tracker.MergeableYes, "automerge")

	r := newRunner(t, f, "")
	// Use codeWithCIGatePrompt() — AutoMergeLabel is intentionally NOT set.
	r.Repo.Prompts = []*config.Prompt{codeWithCIGatePrompt()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(f.merged) != 0 {
		t.Fatalf("auto-merge disabled, must not merge: %+v", f.merged)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/code-done") {
		t.Fatalf("issue should stay at loop/code-done, got %v", got)
	}
}

// TestAutoMergeNoPRYet: pollAutoMerge is a no-op when no PR exists for the
// issue (the agent may still be opening it, or the PR was merged-and-closed
// and the open-PR lookup no longer finds it).
func TestAutoMergeNoPRYet(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done")
	// No prsByPrefix entry.

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithAutoMergePrompt()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(f.merged) != 0 {
		t.Fatalf("no PR, must not merge: %+v", f.merged)
	}
}

// TestAutoMergeWaitingForReviewIdempotent: if the PR already carries the
// waiting-for-review label, the loop does not re-set it (no duplicate API
// write, no stat bump).
func TestAutoMergeWaitingForReviewIdempotent(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done")
	d := seedReadyPR(f, "7", "abc", tracker.CIStatusSuccess, tracker.MergeableYes, config.DefaultWaitingForReviewLabel)

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithAutoMergePrompt()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	// The label set must be unchanged: still exactly one entry, the
	// waiting-for-review label.
	if len(d.Labels) != 1 || d.Labels[0] != config.DefaultWaitingForReviewLabel {
		t.Fatalf("labels = %v, want exactly %q", d.Labels, config.DefaultWaitingForReviewLabel)
	}
}

// TestAutoMergeLabelsEnsured: the automerge and waiting-for-review labels are
// ensured at the start of every Run when AutoMergeLabel is configured.
func TestAutoMergeLabelsEnsured(t *testing.T) {
	f := newFake()
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithAutoMergePrompt()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !f.ensured[config.DefaultAutoMergeLabel] {
		t.Fatalf("automerge label must be ensured: %v", f.ensured)
	}
	if !f.ensured[config.DefaultWaitingForReviewLabel] {
		t.Fatalf("waiting-for-review label must be ensured: %v", f.ensured)
	}
}

// TestAutoMergeCIPendingWaits: a PR whose CI is still running keeps the
// issue at loop/code-done untouched.
func TestAutoMergeCIPendingWaits(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done")
	// No ciStatus entry → pending.
	seedReadyPR(f, "7", "abc", tracker.CIStatusPending, tracker.MergeableYes)

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithAutoMergePrompt()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(f.merged) != 0 {
		t.Fatalf("pending CI must not merge: %+v", f.merged)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/code-done") {
		t.Fatalf("pending CI should leave the issue at loop/code-done, got %v", got)
	}
}

// TestUnknownMergeabilityCountsTowardNudge: repeated UNKNOWN ticks under
// the configured cap leave the issue alone but bump the count meta, so a
// later tick can decide whether the threshold has been crossed. Issue #274.
func TestUnknownMergeabilityCountsTowardNudge(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done")
	seedReadyPR(f, "7", "abc", tracker.CIStatusSuccess, tracker.MergeableUnknown)

	r := newRunner(t, f, "")
	p := codeWithAutoMergePrompt()
	p.MaxUnknownMergeabilityPolls = 3
	r.Repo.Prompts = []*config.Prompt{p}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/code-done") {
		t.Fatalf("first UNKNOWN tick must not relaunch: %v", got)
	}
	if v, ok, _ := r.store(1).Get(unknownMergeabilityCountKey); !ok || v != "1" {
		t.Fatalf("unknown count = (%q, %v), want (\"1\", true)", v, ok)
	}
	if v, ok, _ := r.store(1).Get(conflictFixAttemptsKey); ok && v != "" && v != "0" {
		t.Fatalf("conflict-fix budget must not be bumped on first UNKNOWN tick, got %q", v)
	}
	// A second tick bumps the counter again but still does not relaunch.
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("second Run: %v", err)
	}
	if v, ok, _ := r.store(1).Get(unknownMergeabilityCountKey); !ok || v != "2" {
		t.Fatalf("unknown count after second tick = (%q, %v), want (\"2\", true)", v, ok)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/code-done") {
		t.Fatalf("second UNKNOWN tick under cap must not relaunch: %v", got)
	}
}

// TestUnknownMergeabilityNudgeTriggersRelaunch: once the consecutive
// UNKNOWN streak reaches MaxUnknownMergeabilityPolls, the loop nudges the
// PR by treating it as MergeableNo and resuming the agent to merge base
// into the PR branch (issue #274). The merge-base-in push also forces a
// forge-side mergeability recompute.
func TestUnknownMergeabilityNudgeTriggersRelaunch(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done")
	seedReadyPR(f, "7", "abc", tracker.CIStatusSuccess, tracker.MergeableUnknown)

	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	p := codeWithAutoMergePrompt()
	p.MaxUnknownMergeabilityPolls = 2
	r.Repo.Prompts = []*config.Prompt{p}

	// Seed the count one short of the threshold so the next tick crosses it.
	if err := r.store(1).Set(unknownMergeabilityCountKey, "1"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/code-in-process") {
		t.Fatalf("persistent UNKNOWN should relaunch into in-process: %v", got)
	}
	if v, ok, _ := r.store(1).Get(conflictFixAttemptsKey); !ok || v != "1" {
		t.Fatalf("conflictFixAttempts = (%q, %v), want (\"1\", true)", v, ok)
	}
	// The unknown counter is reset by the fallthrough into MergeableNo
	// so the next UNKNOWN streak starts fresh after the nudge.
	if v, ok, _ := r.store(1).Get(unknownMergeabilityCountKey); ok && v != "" && v != "0" {
		t.Fatalf("unknown count must be cleared after nudge, got %q", v)
	}
	found := false
	for _, c := range f.comments[1] {
		if strings.Contains(c, "merge conflict") || strings.Contains(c, "UNKNOWN") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected an UNKNOWN-nudge comment, got %v", f.comments[1])
	}
}

// TestUnknownMergeabilityNudgeDisabledByZero: when MaxUnknownMergeabilityPolls
// is zero the legacy "wait forever on UNKNOWN" behaviour is preserved —
// the counter is bumped but the relaunch never fires.
func TestUnknownMergeabilityNudgeDisabledByZero(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done")
	seedReadyPR(f, "7", "abc", tracker.CIStatusSuccess, tracker.MergeableUnknown)

	r := newRunner(t, f, "")
	p := codeWithAutoMergePrompt()
	p.MaxUnknownMergeabilityPolls = 0
	r.Repo.Prompts = []*config.Prompt{p}

	// Seed a count well above any plausible threshold.
	if err := r.store(1).Set(unknownMergeabilityCountKey, "999"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/code-done") || contains(got, "loop/code-in-process") {
		t.Fatalf("disabled nudge must not relaunch: %v", got)
	}
}

// TestUnknownMergeabilityCountResetsOnResolved: as soon as mergeability
// resolves to a definite Yes the consecutive-unknown counter is cleared
// so a later UNKNOWN streak starts fresh.
func TestUnknownMergeabilityCountResetsOnResolved(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done")
	seedReadyPR(f, "7", "abc", tracker.CIStatusSuccess, tracker.MergeableYes)

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithAutoMergePrompt()}

	if err := r.store(1).Set(unknownMergeabilityCountKey, "4"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if v, ok, _ := r.store(1).Get(unknownMergeabilityCountKey); ok && v != "" && v != "0" {
		t.Fatalf("unknown count must be cleared once mergeability resolves, got %q", v)
	}
}

// TestMergeFixLaneRunsWhileCodingBudgetFull: a behind-base PR's conflict
// resolution gets its turn on the dedicated merge-fix lane even when the
// coding Concurrency budget is fully occupied by a fresh code run.
// Issue #274 acceptance criterion 1.
func TestMergeFixLaneRunsWhileCodingBudgetFull(t *testing.T) {
	f := newFake()
	// Issue #1 is a fresh code run holding the (Concurrency=1) coding slot.
	f.add(1, "guettli", "open", "loop/code-in-process")
	// Issue #2 is a code-done PR with a merge conflict, queued for a fix.
	f.add(2, "guettli", "open", "loop/code-done")
	// Seed PR fixtures matching seedReadyPR but pointing at issue #2.
	f.prsByPrefix["issue-2-"] = &tracker.PR{
		Number: 7, Head: "issue-2-foo", HeadSHA: "abc", HTMLURL: "https://fake.example/pr/7",
	}
	f.ciStatus["abc"] = tracker.CIStatusSuccess
	f.prDetails[7] = &tracker.PRDetail{
		Number:       7,
		State:        "open",
		Mergeability: tracker.MergeableNo,
		Head:         "issue-2-foo",
		Base:         "main",
		HTMLURL:      "https://fake.example/pr/7",
		Labels:       []string{},
	}

	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	r.Repo.Prompts = []*config.Prompt{codeWithAutoMergePrompt()}
	// Hold a live agent on issue #1 so its coding slot stays occupied
	// across the tick — finish() must not advance it.
	if err := lock.Write(r.lockPath(1), liveProc(t)); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 2); !contains(got, "loop/code-in-process") {
		t.Fatalf("conflict-fix must run on the merge-fix lane even with coding full: %v", got)
	}
	if v, ok, _ := r.store(2).Get(mergeFixActiveKey); !ok || v == "" {
		t.Fatalf("relaunched issue must carry the mergeFixActiveKey marker, got (%q, %v)", v, ok)
	}
	if v, ok, _ := r.store(2).Get(conflictFixAttemptsKey); !ok || v != "1" {
		t.Fatalf("conflictFixAttempts = (%q, %v), want (\"1\", true)", v, ok)
	}
}

// TestMergeFixLaneHoldsSecondConcurrentRelaunch: with MergeFixConcurrency=1
// the second simultaneous conflict-fix is held off until the first frees
// the lane. The held issue stays at OutputLabel (no relaunch, no comment).
// Issue #274 acceptance criterion 1.
func TestMergeFixLaneHoldsSecondConcurrentRelaunch(t *testing.T) {
	f := newFake()
	// Issue #1 is already in the merge-fix lane (carries the marker plus
	// InProcessLabel — modelling a previous tick that started a conflict-fix).
	f.add(1, "guettli", "open", "loop/code-in-process")
	// Issue #2 is a fresh OutputLabel PR with a conflict, ready to relaunch.
	f.add(2, "guettli", "open", "loop/code-done")
	f.prsByPrefix["issue-2-"] = &tracker.PR{
		Number: 8, Head: "issue-2-foo", HeadSHA: "def", HTMLURL: "https://fake.example/pr/8",
	}
	f.ciStatus["def"] = tracker.CIStatusSuccess
	f.prDetails[8] = &tracker.PRDetail{
		Number:       8,
		State:        "open",
		Mergeability: tracker.MergeableNo,
		Head:         "issue-2-foo",
		Base:         "main",
		HTMLURL:      "https://fake.example/pr/8",
		Labels:       []string{},
	}

	r := newRunner(t, f, "")
	p := codeWithAutoMergePrompt()
	p.MergeFixConcurrency = 1
	r.Repo.Prompts = []*config.Prompt{p}

	// Mark issue #1 as occupying the merge-fix lane and hold a live agent
	// for it so finish() does not advance it during this tick.
	if err := r.store(1).Set(mergeFixActiveKey, "1"); err != nil {
		t.Fatal(err)
	}
	if err := lock.Write(r.lockPath(1), liveProc(t)); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 2); !contains(got, "loop/code-done") {
		t.Fatalf("second conflict-fix must be held while lane is full, got %v", got)
	}
	if v, ok, _ := r.store(2).Get(conflictFixAttemptsKey); ok && v != "" && v != "0" {
		t.Fatalf("held conflict-fix must not bump the budget, got %q", v)
	}
	if v, ok, _ := r.store(2).Get(mergeFixActiveKey); ok && v != "" {
		t.Fatalf("held issue must not yet carry the lane marker, got %q", v)
	}
}

// TestMergeFixActiveDoesNotCountAgainstCodingBudget: a single coding slot
// with one merge-fix already running still admits a fresh InputLabel
// issue, because the merge-fix occupies a separate lane. Issue #274.
func TestMergeFixActiveDoesNotCountAgainstCodingBudget(t *testing.T) {
	f := newFake()
	// Issue #1 is a merge-fix relaunch occupying the merge-fix lane (and
	// InProcessLabel). Issue #2 is a fresh InputLabel waiting to start.
	f.add(1, "guettli", "open", "loop/code-in-process")
	f.add(2, "guettli", "open", "loop/code")

	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	p := codeWithAutoMergePrompt()
	p.Concurrency = 1
	r.Repo.Prompts = []*config.Prompt{p}

	if err := r.store(1).Set(mergeFixActiveKey, "1"); err != nil {
		t.Fatal(err)
	}
	if err := lock.Write(r.lockPath(1), liveProc(t)); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 2); !contains(got, "loop/code-in-process") {
		t.Fatalf("fresh InputLabel issue should start despite full coding slot if the occupant is on the merge-fix lane, got %v", got)
	}
}

// TestNoCIChecksTimeoutEscalates: a PR with no CI checks reported leaves
// GetCIStatus reporting pending forever; once the CIPendingTimeout
// watchdog timer fires, pollCIGateOne escalates to NeedSupervisor so the
// issue does not park at the gate forever. Issue #274 acceptance criterion 3.
func TestNoCIChecksTimeoutEscalates(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-ci-pending")
	// PR exists but no ciStatus entry → GetCIStatus returns pending; no
	// checks have ever been posted on the head SHA.
	f.prsByPrefix["issue-1-"] = &tracker.PR{Number: 7, Head: "issue-1-foo", HeadSHA: "abc123"}

	r := newRunner(t, f, "")
	p := codeWithCIGatePrompt()
	p.CIPendingTimeout = 30 * time.Minute
	r.Repo.Prompts = []*config.Prompt{p}

	// Seed the pending-since timer past the configured timeout — modelling
	// a PR whose workflow was never queued and has been waiting hours.
	start := now().Add(-2 * time.Hour).UTC().Format(time.RFC3339)
	if err := r.store(1).Set(ciPendingSinceKey, start); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, SupervisorLabel) {
		t.Fatalf("no-CI watchdog must escalate after timeout: %v", got)
	}
	// The escalation comment names the "no required check has been queued"
	// failure mode so a human reviewer can tell why the gate gave up.
	if len(f.comments[1]) == 0 || !strings.Contains(f.comments[1][0], "no required check") {
		t.Fatalf("expected a no-CI escalation comment, got %v", f.comments[1])
	}
}

// TestStackedPRBlocksMergeWhileParentOpen: a child PR (#8) whose base names
// the parent's head branch (and the parent PR is still open) must not be
// merged by pollAutoMerge even if it would otherwise be ready (issue #293).
func TestStackedPRBlocksMergeWhileParentOpen(t *testing.T) {
	f := newFake()
	// Parent issue/PR: still open. Its head branch is what the child's PR
	// targets, so the FindPRByBranchPrefix(detail.Base) lookup must find it.
	f.add(1, "guettli", "open")
	f.prsByPrefix["issue-1-foo"] = &tracker.PR{
		Number: 7, Head: "issue-1-foo", HeadSHA: "abc",
		HTMLURL: "https://fake.example/pr/7",
	}
	// Child issue/PR: opted into auto-merge, CI green, mergeable, but its
	// base points at the parent's head branch.
	f.add(2, "guettli", "open", "loop/code-done", "automerge")
	f.prsByPrefix["issue-2-"] = &tracker.PR{
		Number: 8, Head: "issue-2-bar", HeadSHA: "def",
		Base: "issue-1-foo", HTMLURL: "https://fake.example/pr/8",
	}
	f.ciStatus["def"] = tracker.CIStatusSuccess
	f.prDetails[8] = &tracker.PRDetail{
		Number: 8, State: "open",
		Mergeability: tracker.MergeableYes,
		Head:         "issue-2-bar", Base: "issue-1-foo",
		HTMLURL: "https://fake.example/pr/8",
		Labels:  []string{"automerge"},
	}

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithAutoMergePrompt()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(f.merged) != 0 {
		t.Fatalf("child PR must not merge while parent #7 is still open, got %+v", f.merged)
	}
	if got := labelsOf(f, 2); !contains(got, "loop/code-done") {
		t.Fatalf("child issue should stay at loop/code-done, got %v", got)
	}
	if len(f.baseUpdates) != 0 {
		t.Fatalf("parent still open, must not retarget, got %+v", f.baseUpdates)
	}
}

// TestStackedPRRetargetsAfterParentMerges: once the parent PR is no longer
// among the open PRs (it merged into base, or was closed without merging),
// the child's base is rewritten to the configured base branch and a comment
// is posted. The tick short-circuits after the retarget so the next tick
// re-polls against the fresh mergeability state.
func TestStackedPRRetargetsAfterParentMerges(t *testing.T) {
	f := newFake()
	// Child issue/PR with base still pointing at parent's branch, but no
	// open PR for that head (parent merged).
	f.add(2, "guettli", "open", "loop/code-done", "automerge")
	f.prsByPrefix["issue-2-"] = &tracker.PR{
		Number: 8, Head: "issue-2-bar", HeadSHA: "def",
		Base: "issue-1-foo", HTMLURL: "https://fake.example/pr/8",
	}
	f.ciStatus["def"] = tracker.CIStatusSuccess
	f.prDetails[8] = &tracker.PRDetail{
		Number: 8, State: "open",
		Mergeability: tracker.MergeableYes,
		Head:         "issue-2-bar", Base: "issue-1-foo",
		HTMLURL: "https://fake.example/pr/8",
		Labels:  []string{"automerge"},
	}

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithAutoMergePrompt()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(f.baseUpdates) != 1 || f.baseUpdates[0].Number != 8 || f.baseUpdates[0].Base != "main" {
		t.Fatalf("expected one UpdatePRBase(#8, \"main\"), got %+v", f.baseUpdates)
	}
	if len(f.merged) != 0 {
		t.Fatalf("must not merge on the retarget tick (mergeability is stale), got %+v", f.merged)
	}
	if got := f.comments[2]; len(got) == 0 || !strings.Contains(got[len(got)-1], "retargeting") {
		t.Fatalf("expected a retarget comment on the child issue, got %v", got)
	}
	if r.stats.stackRetargeted != 1 {
		t.Errorf("stackRetargeted = %d, want 1", r.stats.stackRetargeted)
	}
}

// TestStackedPRRetargetThenMergesOnNextTick: a follow-up tick after the
// retarget finds the PR mergeable into the new base and merges it. This
// confirms the retarget + merge sequence composes cleanly across ticks.
func TestStackedPRRetargetThenMergesOnNextTick(t *testing.T) {
	f := newFake()
	f.add(2, "guettli", "open", "loop/code-done", "automerge")
	f.prsByPrefix["issue-2-"] = &tracker.PR{
		Number: 8, Head: "issue-2-bar", HeadSHA: "def",
		Base: "issue-1-foo", HTMLURL: "https://fake.example/pr/8",
	}
	f.ciStatus["def"] = tracker.CIStatusSuccess
	f.prDetails[8] = &tracker.PRDetail{
		Number: 8, State: "open",
		Mergeability: tracker.MergeableYes,
		Head:         "issue-2-bar", Base: "issue-1-foo",
		HTMLURL: "https://fake.example/pr/8",
		Labels:  []string{"automerge"},
	}

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithAutoMergePrompt()}

	// First tick: retargets.
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("first Run: %v", err)
	}
	if len(f.baseUpdates) != 1 {
		t.Fatalf("first tick should retarget, got %+v", f.baseUpdates)
	}
	// Second tick: now detail.Base == "main", proceeds to merge.
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("second Run: %v", err)
	}
	if len(f.merged) != 1 || f.merged[0].Number != 8 {
		t.Fatalf("expected MergePR(#8) on second tick, got %+v", f.merged)
	}
}

// TestStackedPRRetargetBudgetEscalates: a forge that keeps rejecting the
// retarget edit eventually escalates the issue to NeedSupervisor instead of
// thrashing forever.
func TestStackedPRRetargetBudgetEscalates(t *testing.T) {
	f := newFake()
	f.add(2, "guettli", "open", "loop/code-done", "automerge")
	f.prsByPrefix["issue-2-"] = &tracker.PR{
		Number: 8, Head: "issue-2-bar", HeadSHA: "def",
		Base: "issue-1-foo", HTMLURL: "https://fake.example/pr/8",
	}
	f.ciStatus["def"] = tracker.CIStatusSuccess
	f.prDetails[8] = &tracker.PRDetail{
		Number: 8, State: "open",
		Mergeability: tracker.MergeableYes,
		Head:         "issue-2-bar", Base: "issue-1-foo",
		HTMLURL: "https://fake.example/pr/8",
		Labels:  []string{"automerge"},
	}
	f.failBaseUpdate[8] = true

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithAutoMergePrompt()}

	// Seed the budget at the cap so the next observation escalates.
	if err := r.store(2).Set(retargetAttemptsKey, "3"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 2); !contains(got, SupervisorLabel) {
		t.Fatalf("exhausted retarget budget should escalate, got %v", got)
	}
	if len(f.comments[2]) == 0 || !strings.Contains(f.comments[2][0], "retarget budget exhausted") {
		t.Fatalf("expected a retarget-budget-exhausted comment, got %v", f.comments[2])
	}
}

// TestAutoMergeIgnoresFsCleanupForReadyPR ensures the per-issue clone
// directory created on a previous run does not stop pollAutoMerge from
// detecting "ready". The clone is not consulted on the merge / set-label
// path: only the tracker is.
func TestAutoMergeIgnoresFsCleanupForReadyPR(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done")
	seedReadyPR(f, "7", "abc", tracker.CIStatusSuccess, tracker.MergeableYes, "automerge")

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithAutoMergePrompt()}
	// The OutputLabel transition would normally have removed the clone,
	// but tests run finishOne via Run() so we simulate the cleaned state
	// (clone dir simply does not exist).
	if _, err := os.Stat(r.cloneDir(1)); err == nil {
		t.Fatal("test setup: clone dir should not exist for a clean OutputLabel issue")
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(f.merged) != 1 {
		t.Fatalf("expected one MergePR call, got %+v", f.merged)
	}
}

// TestAutoMergeForLabelAuthorCheck: pollAutoMergeForLabel only merges PRs
// opened by agentloop (not human PRs).
func TestAutoMergeForLabelAuthorCheck(t *testing.T) {
	f := newFake()
	f.add(100, "human", "open", config.DefaultAutoMergeLabel) // human PR - should NOT be merged
	f.prsByNumber[100] = &fakePR{
		Number:  100,
		Head:    "feature-hr", // no issue- prefix
		Base:    "main",
		Labels:  []string{config.DefaultAutoMergeLabel},
		HTMLURL: "https://fake.example/pr/100",
	}
	// seedReadyPR sets User to nil, and PRAuthorIsAgentloop returns false for nil user
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithAutoMergePrompt()}
	r.Repo.Config.BotUsernames = []string{"test-bot"} // human's login is "human", not "test-bot"

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(f.merged) != 0 {
		t.Fatalf("human PR should not be merged by label sweep, got %+v", f.merged)
	}
}

// TestAutoMergeForLabelNoBackingIssue: pollAutoMergeForLabel only merges PRs
// without a backing issue (no issue-<N>- prefix).
func TestAutoMergeForLabelNoBackingIssue(t *testing.T) {
	f := newFake()
	// A PR with issue- prefix has a backing issue - should NOT be merged by label sweep
	f.prsByNumber[200] = &fakePR{
		Number:  200,
		Head:    "issue-999-fix", // has issue- prefix - backed by issue
		Base:    "main",
		Labels:  []string{config.DefaultAutoMergeLabel},
		HTMLURL: "https://fake.example/pr/200",
		User:    &tracker.User{Login: "test-owner"},
	}
	f.ciStatus["sha-200"] = tracker.CIStatusSuccess
	f.prDetails[200] = &tracker.PRDetail{
		Number:       200,
		State:        "open",
		Mergeability: tracker.MergeableYes,
		Head:         "issue-999-fix",
		Base:         "main",
		HTMLURL:      "https://fake.example/pr/200",
		Labels:       []string{config.DefaultAutoMergeLabel},
	}
	f.prsByPrefix["issue-999-"] = &tracker.PR{
		Number:  200,
		Head:    "issue-999-fix",
		HeadSHA: "sha-200",
		HTMLURL: "https://fake.example/pr/200",
	}

	// A PR without issue- prefix - SHOULD be merged by label sweep
	f.prsByNumber[201] = &fakePR{
		Number:  201,
		Head:    "agentloop/sync-upstream", // no issue- prefix
		Base:    "main",
		Labels:  []string{config.DefaultAutoMergeLabel},
		HTMLURL: "https://fake.example/pr/201",
		User:    &tracker.User{Login: "test-owner"},
	}
	f.prsByPrefix["agentloop/sync-upstream"] = &tracker.PR{
		Number:  201,
		Head:    "agentloop/sync-upstream",
		HeadSHA: "sha-201",
		HTMLURL: "https://fake.example/pr/201",
	}
	f.ciStatus["sha-201"] = tracker.CIStatusSuccess
	f.prDetails[201] = &tracker.PRDetail{
		Number:       201,
		State:        "open",
		Mergeability: tracker.MergeableYes,
		Head:         "agentloop/sync-upstream",
		Base:         "main",
		HTMLURL:      "https://fake.example/pr/201",
		Labels:       []string{config.DefaultAutoMergeLabel},
	}

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithAutoMergePrompt()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	// Only the PR without issue- prefix should be merged
	if len(f.merged) != 1 || f.merged[0].Number != 201 {
		t.Fatalf("expected one merge of PR #201, got %+v", f.merged)
	}
}

// TestAutoMergeForLabelCIFailure: pollAutoMergeForLabel doesn't merge PRs
// with failing CI.
func TestAutoMergeForLabelCIFailure(t *testing.T) {
	f := newFake()
	f.prsByNumber[300] = &fakePR{
		Number:  300,
		Head:    "feature-no-issue", // no issue- prefix
		Base:    "main",
		Labels:  []string{config.DefaultAutoMergeLabel},
		HTMLURL: "https://fake.example/pr/300",
		User:    &tracker.User{Login: "test-owner"},
	}
	f.prsByPrefix["feature-no-issue"] = &tracker.PR{
		Number:  300,
		Head:    "feature-no-issue",
		HeadSHA: "sha-300",
		HTMLURL: "https://fake.example/pr/300",
	}
	f.ciStatus["sha-300"] = tracker.CIStatusFailure // failing CI
	f.prDetails[300] = &tracker.PRDetail{
		Number:       300,
		State:        "open",
		Mergeability: tracker.MergeableYes,
		Head:         "feature-no-issue",
		Base:         "main",
		HTMLURL:      "https://fake.example/pr/300",
		Labels:       []string{config.DefaultAutoMergeLabel},
	}

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithAutoMergePrompt()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(f.merged) != 0 {
		t.Fatalf("CI-failed PR should not be merged, got %+v", f.merged)
	}
}
