package loop

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"

	forges "github.com/git-pkgs/forge"

	"github.com/guettli/agentloop/internal/tracker"
)

// codePRClosedComment is the short note left on a code PR when
// reconcileCodePRs closes it because its owning issue is closed or has been
// deleted.
const codePRClosedComment = "agentloop: owning issue closed or missing — closing this orphan code PR."

// reconcileCodePRs closes code PRs whose owning issue is no longer actionable
// (closed, or deleted from the tracker). Without this sweep an issue closed by
// hand, superseded by a duplicate merge, or whose work landed under another
// PR leaves its in-flight code PR open and unmergeable forever (issue #311 /
// PR #283).
//
// Identification: a code PR's head branch is "issue-<N>-<slug>" by the agent's
// naming convention, mirrored by the prefix lookup in pollAutoMerge /
// pollCIGates. The reconcile parses N back out and consults the issue's state.
// PRs labelled PlanPRLabel are skipped — the do-not-merge marker is owned
// by pre-#432 plan PRs (now an issue-body managed block; see plan.go) and
// the "plan-issue-<N>" branch shape would not even parse as a code branch.
//
// Reaping is conservative on purpose. A code PR is closed only when:
//   - the owning issue is closed (the work is moot), or
//   - the owning issue has been deleted from the tracker (no actionable state
//     to fall back on).
//
// An open issue is left alone regardless of label state: an actively-progressing
// PR keeps moving through the loop's CI / auto-merge flows, and an issue
// escalated to NeedSupervisor is intentionally a human's call — they may want
// the PR open to inspect or pick up the work (see #311 / #294).
//
// Idempotent: ListOpenPRs only returns open PRs, so a previously-closed code
// PR is naturally filtered out on the next tick.
func (r *Runner) reconcileCodePRs(ctx context.Context) error {
	prs, err := r.Tracker.ListOpenPRs(ctx)
	if err != nil {
		return fmt.Errorf("list open PRs: %w", err)
	}
	var errs []error
	for _, pr := range prs {
		if slices.Contains(pr.Labels, PlanPRLabel) {
			continue // reconcilePlanPRs handles plan PRs
		}
		issueNum, ok := issueFromCodeBranch(pr.Head)
		if !ok {
			continue // not an agent-opened code PR; leave human work alone
		}
		if err := r.maybeReapCodePR(ctx, pr, issueNum); err != nil {
			errs = append(errs, fmt.Errorf("code PR #%d: %w", pr.Number, err))
		}
	}
	return errors.Join(errs...)
}

// maybeReapCodePR closes one code PR when its owning issue is closed or has
// been deleted. An open issue (in any label state, including NeedSupervisor)
// is left untouched.
func (r *Runner) maybeReapCodePR(ctx context.Context, pr tracker.PR, issueNum int) error {
	issue, err := r.Tracker.GetIssue(ctx, issueNum)
	if errors.Is(err, forges.ErrNotFound) {
		return r.closeCodePR(ctx, pr)
	}
	if err != nil {
		return err
	}
	if issue.State != "closed" {
		return nil
	}
	return r.closeCodePR(ctx, pr)
}

// closeCodePR posts the orphan comment, closes the PR and deletes its head
// branch. The comment is best-effort (a tracker that rejects it must not keep
// the orphan PR open forever) but the close is mandatory. Branch deletion is
// best-effort with ErrNotFound tolerance: the branch may already be gone (e.g.
// the PR came from a fork, or a previous tick raced on the delete).
func (r *Runner) closeCodePR(ctx context.Context, pr tracker.PR) error {
	if err := r.Tracker.CreateComment(ctx, pr.Number, codePRClosedComment); err != nil {
		slog.ErrorContext(ctx, "comment on orphan code PR failed",
			"component", "code-pr", "pr", pr.Number, "err", err)
	}
	if err := r.Tracker.ClosePR(ctx, pr.Number); err != nil {
		return fmt.Errorf("close: %w", err)
	}
	if pr.Head != "" {
		if err := r.Tracker.DeleteBranch(ctx, pr.Head); err != nil && !errors.Is(err, forges.ErrNotFound) {
			slog.ErrorContext(ctx, "delete code PR branch failed",
				"component", "code-pr", "pr", pr.Number, "branch", pr.Head, "err", err)
		}
	}
	r.stats.codePRsReaped++
	return nil
}

// issueFromCodeBranch parses the issue number out of an "issue-<N>" or
// "issue-<N>-<slug>" head branch. Returns (0, false) for any other shape —
// including "plan-issue-<N>", which is excluded by the leading "issue-"
// requirement, and slug-less or non-numeric forms.
func issueFromCodeBranch(branch string) (int, bool) {
	const prefix = "issue-"
	if !strings.HasPrefix(branch, prefix) {
		return 0, false
	}
	rest := branch[len(prefix):]
	end := len(rest)
	if i := strings.Index(rest, "-"); i >= 0 {
		end = i
	}
	if end == 0 {
		return 0, false
	}
	n, err := strconv.Atoi(rest[:end])
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}
