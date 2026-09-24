package loop

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"

	forges "github.com/git-pkgs/forge"

	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/meta"
	"github.com/guettli/agentloop/internal/tracker"
)

// maxReviewCycles bounds how many times a ReviewsPR prompt may send an issue
// back to the coding agent before the issue is escalated to NeedSupervisor.
// Each cycle costs a full code run plus a CI round-trip plus another review,
// so a reviewer and a coder that disagree must not be allowed to trade the
// issue back and forth indefinitely.
//
// Deliberately a constant rather than a per-prompt knob: the maintainer's
// call on the original request was "pick a default, we adapt later"
// (issue #594), and every configurable budget is one more field on an
// already wide prompt schema. Promote it to config when experience says the
// default is wrong.
const maxReviewCycles = 2

// reviewFindingsKey is the per-issue meta key holding the reviewer's findings
// while the issue travels back to the coding prompt. startOne folds it into
// the next coding run's prompt and clears it once that run is dispatched, so
// the findings reach the agent exactly once.
//
// Deliberately NOT in cleanup's key list: cleanup runs on the very transition
// that hands the issue back (finishOne applies the route, then cleans up), so
// clearing it there would drop the findings before the coder ever sees them.
const reviewFindingsKey = "review-findings"

// reviewCyclesKey counts how many times the reviewer has sent this issue back
// to the coding agent. Reset when a review approves — the round is over — and
// at escalation, so a human clearing NeedSupervisor gets a fresh budget rather
// than an issue that re-escalates on its first review (the #1231 trap).
const reviewCyclesKey = "review-cycles"

// reviewPRSection is the advisory appended to a ReviewsPR prompt's run. The
// per-issue clone is reset to the repo's base branch on every start (see
// clone.refresh: fetch --prune, then checkout -B <headBranch>, reset --hard,
// clean -fdx), so an agent that did not check the PR branch out would review
// the base tree and find nothing. The fetch has already happened, so the
// branch is available as origin/<head> without a second network round-trip.
func reviewPRSection(pr *tracker.PR, headBranch string) string {
	return fmt.Sprintf(
		"\n\n---\n\n## agentloop: pull request under review\n\n"+
			"Review PR #%d (%s).\n\n"+
			"- Head branch: `%s` (already fetched; check it out with "+
			"`git checkout -B %s origin/%s`).\n"+
			"- Base branch: `%s`. The diff to review is `git diff %s...HEAD` "+
			"once you are on the head branch.\n"+
			"- The checkout you start in is on `%s`, NOT on the PR — review the "+
			"base branch by mistake and you will find nothing.\n\n"+
			"Your final message is posted as a comment on this PR.\n",
		pr.Number, pr.HTMLURL,
		pr.Head, pr.Head, pr.Head,
		pr.Base, pr.Base,
		headBranch,
	)
}

// reviewFindingsSection is the advisory appended to a coding run that was
// re-queued by a review. The findings are the reviewer's own final message.
func reviewFindingsSection(findings string, cycle int) string {
	return fmt.Sprintf(
		"\n\n---\n\n## agentloop: review findings\n\n"+
			"A reviewing agent looked at your pull request and asked for changes "+
			"(round %d of %d). Address every point below on the same branch and "+
			"push; do not open a new PR. If you disagree with a point, say so in "+
			"your final message and explain why rather than silently skipping it.\n\n"+
			"%s\n",
		cycle, maxReviewCycles, findings)
}

// reviewPRFor resolves the code PR a ReviewsPR prompt is about. It mirrors the
// lookup pollCIGateOne and pollPRFeedbackOne use — the agent names its branch
// "issue-<N>-<slug>", so the prefix (trailing dash included, so issue 1 does
// not match issue 10's branch) finds it — and records the result in per-issue
// meta so the Web UI can link the PR without a forge round-trip.
func (r *Runner) reviewPRFor(ctx context.Context, n int) (*tracker.PR, error) {
	pr, err := r.Tracker.FindPRByBranchPrefix(ctx, fmt.Sprintf("issue-%d-", n))
	if err != nil {
		return nil, err
	}
	if pr == nil {
		return nil, nil
	}
	if err := recordCodePR(r.store(n), pr.Number, pr.HTMLURL); err != nil {
		return nil, err
	}
	return pr, nil
}

// reviewPromptContext returns the section to append to a ReviewsPR prompt's
// run, or an error when there is nothing to review. The caller escalates on
// error: a review prompt with no PR must fail loudly rather than run against
// the base branch and report that it found nothing wrong.
func (r *Runner) reviewPromptContext(ctx context.Context, n int) (string, *tracker.PR, error) {
	pr, err := r.reviewPRFor(ctx, n)
	if err != nil {
		return "", nil, err
	}
	if pr == nil {
		return "", nil, fmt.Errorf("no open pull request found on a branch named issue-%d-*", n)
	}
	return reviewPRSection(pr, r.Repo.Config.HeadBranch), pr, nil
}

// pendingReviewFindings returns the section to append to a coding run when a
// review sent the issue back, or "" when there is none.
func (r *Runner) pendingReviewFindings(n int) (string, error) {
	st := r.store(n)
	findings, ok, err := st.Get(reviewFindingsKey)
	if err != nil || !ok || findings == "" {
		return "", err
	}
	cycle, err := readCounter(st, reviewCyclesKey)
	if err != nil {
		return "", err
	}
	return reviewFindingsSection(findings, cycle), nil
}

// consumeReviewFindings clears the findings once the coding run that received
// them has been dispatched. Cleared after the dispatch (not before) so a crash
// in between re-delivers the findings on the next tick rather than dropping
// them — the same ordering rule the chat lane uses for delivered messages.
func (r *Runner) consumeReviewFindings(ctx context.Context, n int) {
	if err := r.store(n).Delete(reviewFindingsKey); err != nil {
		slog.ErrorContext(ctx, "clear review findings failed", "component", "review", "issue", n, "err", err)
	}
}

// clearReviewState drops both review keys. Called when a review approves (the
// round is over) and at escalation (so clearing NeedSupervisor does not resume
// an issue whose cycle budget is already spent).
func clearReviewState(st *meta.Store) {
	_ = st.Delete(reviewFindingsKey)
	_ = st.Delete(reviewCyclesKey)
}

// recordReviewChangesRequested books one review cycle and stores the findings
// for the coding run the route hands off to. It reports whether the budget is
// exhausted, in which case the caller escalates instead of applying the route:
// a reviewer and a coder that cannot converge need a human, not another lap.
func (r *Runner) recordReviewChangesRequested(n int, findings string) (exhausted bool, cycle int, err error) {
	st := r.store(n)
	count, err := readCounter(st, reviewCyclesKey)
	if err != nil {
		return false, 0, err
	}
	if count >= maxReviewCycles {
		return true, count, nil
	}
	next := count + 1
	if err := st.Set(reviewCyclesKey, strconv.Itoa(next)); err != nil {
		return false, 0, err
	}
	if err := st.Set(reviewFindingsKey, findings); err != nil {
		return false, 0, err
	}
	return false, next, nil
}

// applyReviewRoute settles the bookkeeping a ReviewsPR prompt's verdict
// implies, before finishOne applies the label move. It reports whether the
// issue was escalated instead, in which case the caller must stop: the
// escalation has already rewritten the labels.
//
//   - a route to another prompt's InputLabel is "changes requested": book a
//     cycle and stash the findings for that prompt's next run, or escalate
//     when the budget is spent;
//   - a route to another prompt's OutputLabel is an approval: the round is
//     over, so the review state is cleared;
//   - an escalation clears it too, so a human clearing NeedSupervisor does not
//     resume an issue whose budget is already spent.
func (r *Runner) applyReviewRoute(ctx context.Context, p *config.Prompt, issue forges.Issue, route, target, findings string) (escalated bool, err error) {
	n := issue.Number
	// No verdict at all. The prompt asks for exactly one of three markers, so
	// this is an incomplete run — and parking it on the prompt's own output
	// label would leave the issue in a state no poll acts on and no UI offers
	// an action for. Hand it to a human with the review text already on the
	// PR, the same way triage refuses to apply an unexplained decision.
	if route == "" {
		clearReviewState(r.store(n))
		return true, r.fail(ctx, issue, fmt.Sprintf(
			"agentloop: the %s prompt finished without a verdict (no approve / changes-requested / blocked route). "+
				"Its notes, if any, are on the pull request. Decide by hand: add the coding prompt's input label to "+
				"send it back, or move the issue on yourself.", p.Name))
	}
	if target == SupervisorLabel {
		clearReviewState(r.store(n))
		return false, nil
	}
	if next := r.promptByInputLabel(target); next != nil && next != p {
		exhausted, cycle, err := r.recordReviewChangesRequested(n, findings)
		if err != nil {
			return false, err
		}
		if exhausted {
			r.stats.reviewCyclesExhausted++
			return true, r.fail(ctx, issue, fmt.Sprintf(
				"agentloop: the %s prompt asked for changes again after %d round(s); "+
					"the reviewing and coding agents are not converging, so this needs a human. "+
					"The latest review is on the pull request.",
				p.Name, maxReviewCycles))
		}
		slog.InfoContext(ctx, "review requested changes; handing back to the coding prompt",
			"component", "review", "issue", n, "cycle", cycle, "budget", maxReviewCycles,
			"target", target)
		r.stats.reviewChangesRequested++
		return false, nil
	}
	if owner := r.promptByOutputLabel(target); owner != nil && owner != p {
		clearReviewState(r.store(n))
		r.stats.reviewApproved++
		slog.InfoContext(ctx, "review approved", "component", "review", "issue", n, "target", target)
	}
	return false, nil
}

// promptByOutputLabel returns the prompt that owns label as its OutputLabel,
// or nil. A cross-prompt handoff (the review prompt routing an approved issue
// to the coding prompt's OutputLabel) lands the issue in a state whose polls
// belong to that other prompt, so the handoff has to consult it rather than
// the prompt whose run just finished.
func (r *Runner) promptByOutputLabel(label string) *config.Prompt {
	if label == "" {
		return nil
	}
	for _, p := range r.Repo.Prompts {
		if p.OutputLabel == label {
			return p
		}
	}
	return nil
}

// baselinePRFeedback records the newest comment currently on the PR as the
// PR-feedback watermark, so pollPRFeedback's next tick forwards only comments
// posted after this moment.
//
// It exists for the review handoff. The reviewer's verdict is posted as a PR
// comment by the loop's own account, which is allowlisted and whose body does
// not carry the agentloop: prefix that marks the loop's own status notes — so
// without a baseline the very next tick would forward the review to the coding
// agent as "new maintainer feedback" and relaunch it out of its terminal
// state. Applied only on this new handoff path: the pre-existing entries into
// OutputLabel keep their current behaviour.
func (r *Runner) baselinePRFeedback(ctx context.Context, p *config.Prompt, n int, prNumber int) {
	if p.MaxPRFeedback <= 0 || prNumber <= 0 {
		return
	}
	comments, err := r.Tracker.ListPRComments(ctx, prNumber)
	if err != nil {
		slog.ErrorContext(ctx, "baseline PR feedback: list comments failed",
			"component", "review", "issue", n, "pr", prNumber, "err", err)
		return
	}
	var maxID int64
	for _, c := range comments {
		if c.ID > maxID {
			maxID = c.ID
		}
	}
	if err := r.store(n).Set(prFeedbackLastIDKey, strconv.FormatInt(maxID, 10)); err != nil {
		slog.ErrorContext(ctx, "baseline PR feedback: persist failed",
			"component", "review", "issue", n, "err", err)
	}
}

// handoffToPromptTerminal prepares a cross-prompt handoff to owner's terminal
// state: it baselines both feedback surfaces against owner's budget so the
// polls that own that state do not immediately re-engage on comments that were
// already there — including the review the loop just posted.
func (r *Runner) handoffToPromptTerminal(ctx context.Context, owner *config.Prompt, issue forges.Issue) {
	n := issue.Number
	r.baselineIssueFeedback(ctx, owner, n)
	num, err := r.recordedCodePR(n)
	if err != nil {
		slog.ErrorContext(ctx, "handoff: read recorded code PR failed",
			"component", "review", "issue", n, "err", err)
		return
	}
	r.baselinePRFeedback(ctx, owner, n, num)
}

// recordedCodePR returns the code PR number stored in per-issue meta, or 0
// when none was ever recorded. The meta value survives cleanup on purpose
// (see codePRNumberKey), so it is readable from the terminal transitions too.
func (r *Runner) recordedCodePR(n int) (int, error) {
	v, ok, err := r.store(n).Get(codePRNumberKey)
	if err != nil || !ok || v == "" {
		return 0, err
	}
	num, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("stored code PR number %q for issue %d is not a number: %w", v, n, err)
	}
	return num, nil
}
