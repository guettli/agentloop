package loop

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/guettli/agentloop/internal/config"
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

// TestAutoMergeMergesWhenLabelPresent: the per-PR "automerge" marker plus
// CI-green + mergeable triggers the loop to call MergePR with the configured
// method.
func TestAutoMergeMergesWhenLabelPresent(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done")
	seedReadyPR(f, "7", "abc", tracker.CIStatusSuccess, tracker.MergeableYes, "automerge")

	r := newRunner(t, f, "")
	r.Loop.Prompts = []*config.Prompt{codeWithAutoMergePrompt()}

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
// with a PR-linking comment — no "Closes #N" linkage required.
func TestAutoMergeClosesAlreadyMergedIssue(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done")
	d := seedReadyPR(f, "7", "abc", tracker.CIStatusSuccess, tracker.MergeableYes)
	d.Merged = true
	d.State = "merged"

	r := newRunner(t, f, "")
	r.Loop.Prompts = []*config.Prompt{codeWithAutoMergePrompt()}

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

// TestAutoMergeMergesWhenIssueHasLabel: the "automerge" marker on the ISSUE
// (not the PR) plus CI-green + mergeable also triggers the merge, so an operator
// can opt an issue in once, up front, and have it carry through the loop/* state
// machine to the eventual code PR.
func TestAutoMergeMergesWhenIssueHasLabel(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done", "automerge")
	seedReadyPR(f, "7", "abc", tracker.CIStatusSuccess, tracker.MergeableYes) // PR carries NO automerge label

	r := newRunner(t, f, "")
	r.Loop.Prompts = []*config.Prompt{codeWithAutoMergePrompt()}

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
	r.Loop.Prompts = []*config.Prompt{codeWithAutoMergePrompt()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(f.merged) != 0 {
		t.Fatalf("CI-pending PR must not be merged, got %+v", f.merged)
	}
	if !containsString(d.Labels, "automerge") {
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
	r.Loop.Prompts = []*config.Prompt{codeWithAutoMergePrompt()}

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

// TestAutoMergeReviewModeClearsWaitingWhenCIBreaks: a stale
// waiting-for-review label is removed as soon as the loop re-engages to heal
// a failing CI on a done PR.
func TestAutoMergeReviewModeClearsWaitingWhenCIBreaks(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done")
	d := seedReadyPR(f, "7", "abc", tracker.CIStatusFailure, tracker.MergeableYes, config.DefaultWaitingForReviewLabel)

	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	r.Loop.Prompts = []*config.Prompt{codeWithAutoMergePrompt()}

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
	r.Loop.Prompts = []*config.Prompt{codeWithAutoMergePrompt()}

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
	r.Loop.Prompts = []*config.Prompt{codeWithAutoMergePrompt()}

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
	r.Loop.Prompts = []*config.Prompt{p}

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
	r.Loop.Prompts = []*config.Prompt{codeWithAutoMergePrompt()}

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
	r.Loop.Prompts = []*config.Prompt{codeWithCIGatePrompt()}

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
	r.Loop.Prompts = []*config.Prompt{codeWithAutoMergePrompt()}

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
	r.Loop.Prompts = []*config.Prompt{codeWithAutoMergePrompt()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	// The label set must be unchanged: still exactly one entry, the
	// waiting-for-review label.
	if len(d.Labels) != 1 || d.Labels[0] != config.DefaultWaitingForReviewLabel {
		t.Fatalf("labels = %v, want exactly %q", d.Labels, config.DefaultWaitingForReviewLabel)
	}
}

// TestAutoMergeLabelsEnsured: the waiting-for-review label is ensured at the
// start of every Run when AutoMergeLabel is configured.
func TestAutoMergeLabelsEnsured(t *testing.T) {
	f := newFake()
	r := newRunner(t, f, "")
	r.Loop.Prompts = []*config.Prompt{codeWithAutoMergePrompt()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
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
	r.Loop.Prompts = []*config.Prompt{codeWithAutoMergePrompt()}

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

// TestAutoMergeIgnoresFsCleanupForReadyPR ensures the per-issue clone
// directory created on a previous run does not stop pollAutoMerge from
// detecting "ready". The clone is not consulted on the merge / set-label
// path: only the tracker is.
func TestAutoMergeIgnoresFsCleanupForReadyPR(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done")
	seedReadyPR(f, "7", "abc", tracker.CIStatusSuccess, tracker.MergeableYes, "automerge")

	r := newRunner(t, f, "")
	r.Loop.Prompts = []*config.Prompt{codeWithAutoMergePrompt()}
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
