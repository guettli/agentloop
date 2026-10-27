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

// codePRRecoveredSparedComment is the note left — once — on a code PR whose
// owning ci-failure issue was auto-closed as "green again" while the PR was
// still open (see ciRecoveredClosedKey). The PR is left open and its branch
// untouched: it is most likely the fix that made CI green in the first place.
const codePRRecoveredSparedComment = "agentloop: the owning ci-failure issue was auto-closed because CI went green again while this PR was still open. " +
	"Not closing this PR — review and merge it, or close it by hand if the failure is genuinely gone."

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
// Reaping is conservative on purpose. A code PR is closed only when BOTH:
//   - the loop itself opened the PR (it carries the agentloop:issue-link
//     managed block; see codePROpenedByLoop), and
//   - the owning issue is closed (the work is moot) or has been deleted from
//     the tracker (no actionable state to fall back on).
//
// The loop-ownership requirement is #1071: a human's follow-up PR on an
// "issue-<N>-*" branch whose issue was just closed by the first PR of a two-PR
// change must not be reaped just because the branch name references a closed
// issue.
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
// been deleted, but only when the loop itself opened the PR. An open issue (in
// any label state, including NeedSupervisor) is left untouched, and a PR the
// loop did not open — a human's follow-up or hand-opened PR that merely sits on
// an "issue-<N>-*" branch — is spared regardless of the issue's state (#1071).
//
// A closed issue the loop itself auto-closed as "CI is green again" is spared
// too (#1490): that close is a guess about the default branch, and this PR is
// quite possibly the fix that made CI green. The ErrNotFound branch keeps
// today's behaviour — a deleted issue has no recovery story to appeal to.
func (r *Runner) maybeReapCodePR(ctx context.Context, pr tracker.PR, issueNum int) error {
	issue, err := r.Tracker.GetIssue(ctx, issueNum)
	if errors.Is(err, forges.ErrNotFound) {
		return r.reapIfLoopOpened(ctx, pr)
	}
	if err != nil {
		return err
	}
	if issue.State != "closed" {
		return nil
	}
	runURL, recovered, err := r.store(issueNum).Get(ciRecoveredClosedKey)
	if err != nil {
		return fmt.Errorf("read %s: %w", ciRecoveredClosedKey, err)
	}
	if !recovered {
		return r.reapIfLoopOpened(ctx, pr)
	}
	return r.spareRecoveredCodePR(ctx, pr, issueNum, runURL)
}

// spareRecoveredCodePR leaves pr open — no close, no branch delete, no
// supervisor ping — and explains why on the PR exactly once. The spare is
// re-evaluated on every tick for as long as the PR stays open, so the comment
// is keyed on the PR number in ciRecoveredPRNotedKey rather than posted each
// time round.
//
// A PR the loop did not open gets no comment either: #1071's "leave another
// author's PR entirely alone" is unconditional, and such a PR was never a reap
// candidate in the first place, so there is nothing to explain.
func (r *Runner) spareRecoveredCodePR(ctx context.Context, pr tracker.PR, issueNum int, runURL string) error {
	opened, err := r.codePROpenedByLoop(ctx, pr)
	if err != nil {
		return err
	}
	if !opened {
		slog.InfoContext(ctx, "leaving non-loop code PR on an auto-closed ci-failure issue alone",
			"component", "code-pr", "pr", pr.Number, "branch", pr.Head, "issue", issueNum)
		return nil
	}
	st := r.store(issueNum)
	noted, _, err := st.Get(ciRecoveredPRNotedKey)
	if err != nil {
		return fmt.Errorf("read %s: %w", ciRecoveredPRNotedKey, err)
	}
	if noted != strconv.Itoa(pr.Number) {
		if err := r.Tracker.CreatePRComment(ctx, pr.Number, codePRRecoveredSparedComment); err != nil {
			slog.ErrorContext(ctx, "comment on spared code PR failed",
				"component", "code-pr", "pr", pr.Number, "err", err)
		}
		if err := st.Set(ciRecoveredPRNotedKey, strconv.Itoa(pr.Number)); err != nil {
			return fmt.Errorf("set %s: %w", ciRecoveredPRNotedKey, err)
		}
	}
	slog.InfoContext(ctx, "owning ci-failure issue was auto-closed as recovered; leaving code PR open",
		"component", "code-pr", "pr", pr.Number, "branch", pr.Head,
		"issue", issueNum, "run_url", runURL)
	r.stats.codePRsSparedRecovered++
	return nil
}

// reapIfLoopOpened closes pr only if the loop opened it (codePROpenedByLoop).
// A PR the loop did not open is left alone: closing another author's PR — a
// follow-up on an already-closed issue, or a hand-opened PR awaiting merge — is
// exactly the #1071 regression this guards against.
func (r *Runner) reapIfLoopOpened(ctx context.Context, pr tracker.PR) error {
	opened, err := r.codePROpenedByLoop(ctx, pr)
	if err != nil {
		return err
	}
	if !opened {
		slog.InfoContext(ctx, "leaving non-loop code PR on closed/missing issue alone",
			"component", "code-pr", "pr", pr.Number, "branch", pr.Head)
		return nil
	}
	return r.closeCodePR(ctx, pr)
}

// codePROpenedByLoop reports whether a code PR was opened and is being driven
// by the loop, as opposed to a human's PR that happens to sit on an
// "issue-<N>-*" branch. The signal is the agentloop:issue-link managed block
// that syncCodePRIssueLink stamps on every code PR the loop takes through its
// CI-gate flow; a hand-opened PR never carries it.
//
// The body marker is used deliberately rather than the PR author: in a
// single-account deployment the loop runs under the maintainer's own login, so
// an author check could not tell the loop's PRs apart from that same
// maintainer's hand-opened ones — which is precisely the PR reaped in #1071.
// The marker is robust regardless of account and works on non-GitHub forges.
func (r *Runner) codePROpenedByLoop(ctx context.Context, pr tracker.PR) (bool, error) {
	body, err := r.Tracker.GetPRBody(ctx, pr.Number)
	if err != nil {
		return false, fmt.Errorf("get PR #%d body: %w", pr.Number, err)
	}
	return hasManagedSection(body, issueLinkMarker), nil
}

// closeCodePR posts the orphan comment, closes the PR and deletes its head
// branch. The comment is best-effort (a tracker that rejects it must not keep
// the orphan PR open forever) but the close is mandatory. Branch deletion is
// best-effort with ErrNotFound tolerance: the branch may already be gone (e.g.
// the PR came from a fork, or a previous tick raced on the delete).
func (r *Runner) closeCodePR(ctx context.Context, pr tracker.PR) error {
	if err := r.Tracker.CreatePRComment(ctx, pr.Number, codePRClosedComment); err != nil {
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
