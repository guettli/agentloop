package loop

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	forges "github.com/git-pkgs/forge"

	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/meta"
	"github.com/guettli/agentloop/internal/tracker"
)

// reviewFindingsKey is the per-issue meta key holding the reviewer's findings
// while the issue travels back to the coding prompt. startOne folds it into
// the next coding run's prompt and clears it once that run is dispatched, so
// the findings reach the agent exactly once.
//
// Deliberately NOT in cleanup's key list: cleanup runs on the very transition
// that hands the issue back (finishOne applies the route, then cleans up), so
// clearing it there would drop the findings before the coder ever sees them.
const reviewFindingsKey = "review-findings"

// reviewFindingsForKey records which prompt's InputLabel the findings were
// routed to. Only a run of that prompt consumes them: a human who moves the
// issue somewhere else (loop/plan, loop/triage, ...) must not have the
// planner handed "address every point below on the same branch and push",
// and must not have the findings silently consumed before the coding agent
// ever sees them.
const reviewFindingsForKey = "review-findings-for"

// reviewFindingsBranchKey records the PR branch the findings are about, so the
// hand-back instruction can name the branch to fetch. The per-issue clone is
// re-created from the base branch before the coding run starts.
const reviewFindingsBranchKey = "review-findings-branch"

// reviewFindingsBudgetKey records the reviewing prompt's cycle budget at the
// time of the hand-back, so the coding run is told the real number of rounds
// rather than a guess made by scanning the prompt set.
const reviewFindingsBudgetKey = "review-findings-budget"

// reviewVerdictRunKey records the run directory whose verdict has already been
// booked. finishOne is re-entrant — a failed SetLabels leaves the issue in
// InProcessLabel with its run output intact, and the next tick finishes the
// same run again — so without this a transient forge error would spend a
// review cycle every tick until the budget escalated the issue.
const reviewVerdictRunKey = "review-verdict-run"

// reviewCyclesKey counts how many times the reviewer has sent this issue back
// to the coding agent. Reset when a review approves — the round is over — and
// at escalation, so a human clearing NeedSupervisor gets a fresh budget rather
// than an issue that re-escalates on its first review (the #1231 trap).
const reviewCyclesKey = "review-cycles"

// reviewPRSection is the advisory appended to a ReviewsPR prompt's run. The
// per-issue clone is reset to the repo's base branch at the start of every run
// (see clone.refresh), and a freshly-seeded clone is worse than stale: it is
// made with "git clone --local" from the shared cache, which maps only the
// cache's local heads, so the PR's branch is not present even as
// origin/<head>. Hence the explicit fetch — the same thing stackAdvisory does
// for the stacked-PR case. Without it the agent would review the base branch
// and report that it found nothing wrong.
func reviewPRSection(pr *tracker.PR, headBranch string) string {
	return fmt.Sprintf(
		"\n\n---\n\n## agentloop: pull request under review\n\n"+
			"Review PR #%d (%s).\n\n"+
			"1. `git fetch origin %s` — the checkout you start in is on `%s`, "+
			"NOT on the PR, and the PR's branch may not be present at all yet.\n"+
			"2. `git checkout -B %s FETCH_HEAD` to put the PR's head in your "+
			"working tree.\n"+
			"3. The diff to review is `git diff origin/%s...HEAD`.\n\n"+
			"Review only. Do not commit, and do not push to this branch — "+
			"agentloop hands your findings to the coding agent, which owns the "+
			"change.\n\n"+
			"Your final message is posted as a comment on this PR.\n",
		pr.Number, pr.HTMLURL,
		pr.Head, headBranch,
		pr.Head,
		pr.Base,
	)
}

// reviewFindingsSection is the advisory appended to a coding run that was
// re-queued by a review. The findings are the reviewer's own final message.
func reviewFindingsSection(findings, branch string, cycle, budget int) string {
	return fmt.Sprintf(
		"\n\n---\n\n## agentloop: review findings\n\n"+
			"A reviewing agent looked at your pull request and asked for changes "+
			"(round %d of %d). Address every point below on the same branch and "+
			"push; do not open a new PR. If you disagree with a point, say so in "+
			"your final message and explain why rather than silently skipping it.\n\n"+
			"Your working tree was re-created from the base branch, so start with "+
			"`git fetch origin %s` and `git checkout -B %s FETCH_HEAD` to get back "+
			"onto your PR.\n\n"+
			"%s\n",
		cycle, budget, branch, branch, findings)
}

// reviewPRFor resolves the code PR a ReviewsPR prompt is about. It mirrors the
// lookup pollCIGateOne and pollPRFeedbackOne use — the agent names its branch
// "issue-<N>-<slug>", so the prefix (trailing dash included, so issue 1 does
// not match issue 10's branch) finds it — and records the result in per-issue
// meta so the Web UI can link the PR without a forge round-trip.
func (r *Runner) reviewPRFor(ctx context.Context, n int) (*tracker.PR, error) {
	pr, err := r.Tracker.FindPRByBranchPrefix(ctx, fmt.Sprintf("issue-%d-", n), r.acceptPR)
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

// reviewPRAlreadyMerged reports whether the issue's recorded code PR has been
// merged. FindPRByBranchPrefix only returns OPEN PRs, so a PR merged by hand
// while the issue waited its turn at loop/review looks identical to "the agent
// never opened one" — and escalating that would hand a human an issue whose
// work has already landed. The CI gate has handleMissingCodePR for the same
// race; this is the review lane's equivalent.
func (r *Runner) reviewPRAlreadyMerged(ctx context.Context, n int) bool {
	num, err := r.recordedCodePR(n)
	if err != nil || num <= 0 {
		return false
	}
	detail, err := r.Tracker.GetPR(ctx, num)
	if err != nil || detail == nil {
		return false // transient forge error: treat as "not merged", retry next tick
	}
	if r.forgetStrangerCodePR(n, detail) {
		return false
	}
	return detail.Merged || detail.State == "merged"
}

// reviewHandoffPrompt returns the prompt that hands issues to this review
// prompt — the one whose CIPassLabel is the review prompt's InputLabel. Its
// OutputLabel is where an issue belongs when the review is skipped because the
// PR already merged: that is the state pollAutoMerge's merged-PR reconciler
// watches, so the issue is closed there rather than stranded.
func (r *Runner) reviewHandoffPrompt(p *config.Prompt) *config.Prompt {
	for _, c := range r.Repo.Prompts {
		if c.CIPassLabel != "" && c.CIPassLabel == p.InputLabel {
			return c
		}
	}
	return nil
}

// pendingReviewFindings returns the section to append to p's run when a review
// sent the issue back to p, or "" when there is none (or when the findings
// were routed to a different prompt).
func (r *Runner) pendingReviewFindings(p *config.Prompt, n int) (string, error) {
	st := r.store(n)
	findings, ok, err := st.Get(reviewFindingsKey)
	if err != nil || !ok || findings == "" {
		return "", err
	}
	target, _, err := st.Get(reviewFindingsForKey)
	if err != nil {
		return "", err
	}
	if target != p.InputLabel {
		// Routed to another prompt. Leave the findings alone: the prompt they
		// were meant for may still get its turn.
		return "", nil
	}
	branch, _, err := st.Get(reviewFindingsBranchKey)
	if err != nil {
		return "", err
	}
	cycle, err := readCounter(st, reviewCyclesKey)
	if err != nil {
		return "", err
	}
	budget, err := readCounter(st, reviewFindingsBudgetKey)
	if err != nil {
		return "", err
	}
	return reviewFindingsSection(findings, branch, cycle, budget), nil
}

// consumeReviewFindings clears the findings once the coding run that received
// them has been dispatched. Cleared after the dispatch (not before) so a crash
// in between re-delivers the findings on the next tick rather than dropping
// them — the same ordering rule the chat lane uses for delivered messages.
func (r *Runner) consumeReviewFindings(ctx context.Context, n int) {
	st := r.store(n)
	for _, key := range []string{reviewFindingsKey, reviewFindingsForKey, reviewFindingsBranchKey, reviewFindingsBudgetKey} {
		if err := st.Delete(key); err != nil {
			slog.ErrorContext(ctx, "clear review findings failed",
				"component", "review", "issue", n, "key", key, "err", err)
		}
	}
}

// clearReviewState drops every review key. Called when a review approves (the
// round is over) and at escalation (so clearing NeedSupervisor does not resume
// an issue whose cycle budget is already spent).
func clearReviewState(st *meta.Store) {
	for _, key := range []string{
		reviewFindingsKey, reviewFindingsForKey, reviewFindingsBranchKey,
		reviewFindingsBudgetKey, reviewCyclesKey, reviewVerdictRunKey,
		reviewTargetKey, reviewApprovalAdvanceKey,
	} {
		_ = st.Delete(key)
	}
}

// recordReviewChangesRequested books one review cycle and stores the findings
// for the coding run the route hands off to. It reports whether the budget is
// exhausted, in which case the caller escalates instead of applying the route:
// a reviewer and a coder that cannot converge need a human, not another lap.
func (r *Runner) recordReviewChangesRequested(n, budget int, target, branch, findings string) (exhausted bool, cycle int, err error) {
	st := r.store(n)
	count, err := readCounter(st, reviewCyclesKey)
	if err != nil {
		return false, 0, err
	}
	if count >= budget {
		return true, count, nil
	}
	next := count + 1
	for _, kv := range []struct{ key, val string }{
		{reviewCyclesKey, strconv.Itoa(next)},
		{reviewFindingsKey, findings},
		{reviewFindingsForKey, target},
		{reviewFindingsBranchKey, branch},
		{reviewFindingsBudgetKey, strconv.Itoa(budget)},
	} {
		if err := st.Set(kv.key, kv.val); err != nil {
			return false, 0, err
		}
	}
	return false, next, nil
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

// handoffToPromptTerminal prepares a cross-prompt handoff to owner's terminal
// state: the polls that own that state are owner's, so the issue-comment
// watermark has to be taken against owner's budget rather than against the
// prompt whose run just finished.
//
// The PR surface deliberately needs no watermark: the review the loop posts
// there is prefixed with agentloopCommentPrefix, so filterNewFeedbackComments
// skips it by construction. That is stronger than a watermark, which would
// have to be read back through the forge mirror immediately after the write
// and can therefore miss the very comment it is meant to cover.
func (r *Runner) handoffToPromptTerminal(ctx context.Context, owner *config.Prompt, issue forges.Issue) {
	r.baselineIssueFeedback(ctx, owner, issue.Number)
}

// applyReviewRoute settles the bookkeeping a ReviewsPR prompt's verdict
// implies, before finishOne applies the label move. It reports whether the
// issue was escalated instead, in which case the caller must stop: the
// escalation has already rewritten the labels.
//
//   - no route at all is an incomplete run — the prompt asks for exactly one
//     of three markers — so it goes to a human rather than parking on a label
//     no poll acts on;
//   - a route to another prompt's InputLabel is "changes requested": book a
//     cycle and stash the findings for that prompt's next run, or escalate
//     when the budget is spent;
//   - a route to another prompt's OutputLabel is an approval: the round is
//     over, so the review state is cleared;
//   - an escalation clears it too, so a human clearing NeedSupervisor does not
//     resume an issue whose budget is already spent.
func (r *Runner) applyReviewRoute(ctx context.Context, p *config.Prompt, issue forges.Issue, route, target, findings string) (escalated bool, err error) {
	n := issue.Number
	st := r.store(n)
	// finishOne is re-entrant: a failed SetLabels leaves the issue in
	// InProcessLabel with its run output intact, and the next tick finishes the
	// same run again. Book each run's verdict exactly once, or a transient
	// forge error would spend a review cycle per tick until the budget
	// escalated an issue whose reviewer asked for changes just once.
	run := latestRunName(st)
	if booked, ok, err := st.Get(reviewVerdictRunKey); err != nil {
		return false, err
	} else if ok && run != "" && booked == run {
		slog.InfoContext(ctx, "review verdict already booked for this run; not re-counting",
			"component", "review", "issue", n, "run", run)
		return false, nil
	}

	if route == "" {
		clearReviewState(st)
		return true, r.fail(ctx, issue, fmt.Sprintf(
			"agentloop: the %s prompt finished without a verdict (no approve / changes-requested / blocked route). "+
				"Its notes, if any, are on the pull request. Decide by hand: add the coding prompt's input label to "+
				"send it back, or move the issue on yourself.", p.Name))
	}
	if target == SupervisorLabel {
		clearReviewState(st)
		return false, nil
	}
	if next := r.promptByInputLabel(target); next != nil && next != p {
		branch := ""
		if pr, err := r.reviewPRFor(ctx, n); err == nil && pr != nil {
			branch = pr.Head
		}
		exhausted, cycle, err := r.recordReviewChangesRequested(n, p.MaxReviewCycles, target, branch, findings)
		if err != nil {
			return false, err
		}
		if exhausted {
			r.stats.reviewCyclesExhausted++
			return true, r.fail(ctx, issue, fmt.Sprintf(
				"agentloop: the %s prompt asked for changes again after %d round(s); "+
					"the reviewing and coding agents are not converging, so this needs a human. "+
					"The latest review is on the pull request.",
				p.Name, p.MaxReviewCycles))
		}
		slog.InfoContext(ctx, "review requested changes; handing back to the coding prompt",
			"component", "review", "issue", n, "cycle", cycle, "budget", p.MaxReviewCycles,
			"target", target, "branch", branch)
		r.stats.reviewChangesRequested++
		r.markReviewVerdictBooked(ctx, n, run)
		return false, nil
	}
	if owner := r.promptByOutputLabel(target); owner != nil && owner != p {
		// Record the approval BEFORE clearing the review state: auto-merge now
		// requires it, so an approval that is not written down is an issue whose
		// PR a human has to merge (issue #1411). clearReviewState deliberately
		// leaves this key alone — it is the durable fact "this PR was reviewed",
		// not per-round bookkeeping.
		// Bind the approval to the PR and head commit the reviewer was handed
		// at dispatch (guettli/agentloop#1596), so it cannot carry over to a
		// different PR on the same branch prefix or to commits pushed later.
		approval := fmt.Sprintf("%s@%s", p.Name, r.now().UTC().Format(time.RFC3339))
		if target, ok, err := st.Get(reviewTargetKey); err != nil {
			return false, err
		} else if ok && target != "" {
			approval += " " + target
		} else {
			slog.WarnContext(ctx, "review approved, but which PR head it reviewed was not recorded; auto-merge will leave this PR to a human",
				"component", "review", "issue", n)
		}
		if err := st.Set(reviewApprovedKey, approval); err != nil {
			return false, err
		}
		clearReviewState(st)
		r.stats.reviewApproved++
		slog.InfoContext(ctx, "review approved", "component", "review", "issue", n, "target", target)
	}
	return false, nil
}

// reviewApprovedKey records that a ReviewsPR prompt approved this issue's pull
// request, as "<prompt name>@<RFC3339> pr=<N> sha=<head SHA>" — the PR and
// commit the reviewer was handed (reviewTargetKey). The gate only honours it
// for that PR at that head (guettli/agentloop#1596); before that the approval
// was per issue, so it carried over to any later PR on an "issue-<N>-" branch
// and to any commit pushed after the review. Unlike every other review key it
// SURVIVES clearReviewState: it is the durable fact "a reviewer approved this
// PR", not per-round bookkeeping, and auto-merge now refuses to merge without it.
//
// Before issue #1411 the review gate was purely positional — pollAutoMerge scans
// the coding prompt's OutputLabel, and with a review wired that label is only
// reachable through the reviewer's approve route. Positional is enough until
// something puts an issue at that label another way: a human moving a label by
// hand, a half-applied route, or a future degraded path. The park this issue
// added makes "unreviewed" an ordinary, expected state rather than an anomaly,
// so the invariant is now checked rather than assumed.
const reviewApprovedKey = "review-approved"

// reviewTargetKey records, at review dispatch, the PR and head commit the
// reviewer is about to review, as "pr=<N> sha=<head SHA>". An approval copies
// it into reviewApprovedKey: the head at verdict time would be wrong, because a
// commit pushed while the review ran was never reviewed.
const reviewTargetKey = "review-target"

// reviewApprovalAdvanceKey records "<approved SHA> <RFC3339 armed-at>
// [<new head>]" after the loop asked the forge to merge base into a reviewed
// PR's head (updateBranchBehind, #970). That merge commit is the loop's own
// doing, not new code, so the gate may carry the approval over to the new head
// instead of stalling every BEHIND update on a human. The marker is
// deliberately narrow (guettli/agentloop#1596):
//   - latched early: the first auto-merge tick that sees a different head
//     (observeApprovalAdvance) records it, if that is within
//     reviewApprovalAdvanceWindow of the update. The window measures how long
//     the update took to land, not how long CI then takes on the new head —
//     CI slower than the window must not void the approval;
//   - bounded: an update whose head change is not seen within the window is
//     dropped, so it cannot sit armed and later launder a foreign push;
//   - exact: the gate only re-binds to the latched head, and only when the
//     forge confirms it still contains the approved commit
//     (tracker.AncestryChecker); any other head consumes the marker;
//   - cleared by clearReviewState, so a new approval or an escalation drops it.
//
// Healing runs (relaunchSession) do not arm it: their result goes back through
// the CI gate and, with a review wired, gets its own review and approval.
const reviewApprovalAdvanceKey = "review-approval-advance"

// reviewApprovalAdvanceWindow bounds how long after a loop-driven branch
// update its new head may first be seen and still inherit the approval.
const reviewApprovalAdvanceWindow = time.Hour

// reviewTarget renders the PR binding stored in reviewTargetKey.
func reviewTarget(pr *tracker.PR) string {
	return fmt.Sprintf("pr=%d sha=%s", pr.Number, pr.HeadSHA)
}

// parseReviewApproval extracts the PR number and head SHA a reviewApprovedKey
// value is bound to. ok is false for an unbound approval (one recorded before
// #1596, or with no dispatch-time target).
func parseReviewApproval(v string) (pr int, sha string, ok bool) {
	for _, f := range strings.Fields(v) {
		switch {
		case strings.HasPrefix(f, "pr="):
			pr, _ = strconv.Atoi(strings.TrimPrefix(f, "pr="))
		case strings.HasPrefix(f, "sha="):
			sha = strings.TrimPrefix(f, "sha=")
		}
	}
	return pr, sha, pr > 0 && sha != ""
}

// shortSHA abbreviates a commit SHA for a human-facing message.
func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

// rebindReviewApproval rewrites the approval's sha= field to sha.
func rebindReviewApproval(v, sha string) string {
	fields := strings.Fields(v)
	for i, f := range fields {
		if strings.HasPrefix(f, "sha=") {
			fields[i] = "sha=" + sha
		}
	}
	return strings.Join(fields, " ")
}

// noteLoopAdvancesReviewedHead arms reviewApprovalAdvanceKey after the loop
// asked the forge to update pr's branch. It only arms when the recorded
// approval is bound to exactly this PR and head; otherwise there is nothing
// reviewed to carry forward and the gate's normal rules apply.
func (r *Runner) noteLoopAdvancesReviewedHead(n int, pr *tracker.PR) {
	st := r.store(n)
	v, ok, err := st.Get(reviewApprovedKey)
	if err != nil || !ok {
		return
	}
	num, sha, bound := parseReviewApproval(v)
	if !bound || num != pr.Number || sha != pr.HeadSHA {
		return
	}
	if err := st.Set(reviewApprovalAdvanceKey, sha+" "+r.now().UTC().Format(time.RFC3339)); err != nil {
		slog.Error("record loop-driven head advance failed",
			"component", "review", "issue", n, "pr", pr.Number, "err", err)
	}
}

// approvalAdvance is a parsed reviewApprovalAdvanceKey.
type approvalAdvance struct {
	sha   string    // the approved head the update started from
	armed time.Time // when the loop asked for the update
	seen  string    // the new head, once a tick within the window saw it
}

// readApprovalAdvance parses reviewApprovalAdvanceKey. ok is false when the
// marker is absent or unparseable.
func readApprovalAdvance(st *meta.Store) (adv approvalAdvance, ok bool) {
	v, present, err := st.Get(reviewApprovalAdvanceKey)
	if err != nil || !present {
		return approvalAdvance{}, false
	}
	f := strings.Fields(v)
	if len(f) != 2 && len(f) != 3 {
		return approvalAdvance{}, false
	}
	t, err := time.Parse(time.RFC3339, f[1])
	if err != nil {
		return approvalAdvance{}, false
	}
	adv = approvalAdvance{sha: f[0], armed: t}
	if len(f) == 3 {
		adv.seen = f[2]
	}
	return adv, true
}

// observeApprovalAdvance runs on every auto-merge tick that resolved the PR,
// before CI is consulted. While the marker is armed and unlatched it either
// latches the first different head seen within the window, or drops the marker
// once the window has passed with the head unchanged (the update never landed)
// or with a head first seen too late.
func (r *Runner) observeApprovalAdvance(n int, pr *tracker.PR) {
	st := r.store(n)
	adv, ok := readApprovalAdvance(st)
	if !ok || adv.seen != "" || pr.HeadSHA == "" {
		return
	}
	inWindow := r.now().Sub(adv.armed) <= reviewApprovalAdvanceWindow
	switch {
	case pr.HeadSHA == adv.sha && inWindow:
		return // the update has not landed yet
	case pr.HeadSHA == adv.sha || !inWindow:
		_ = st.Delete(reviewApprovalAdvanceKey)
	default:
		if err := st.Set(reviewApprovalAdvanceKey, adv.sha+" "+adv.armed.UTC().Format(time.RFC3339)+" "+pr.HeadSHA); err != nil {
			slog.Error("latch loop-driven head advance failed", "component", "review", "issue", n, "err", err)
		}
	}
}

// isAncestor asks the forge whether ancestor is reachable from head. Any
// failure, or a tracker without the capability, answers false: the caller
// then holds the PR for a human, which is the safe side.
func (r *Runner) isAncestor(ctx context.Context, ancestor, head string) bool {
	ac, ok := r.Tracker.(tracker.AncestryChecker)
	if !ok {
		return false
	}
	yes, err := ac.IsAncestor(ctx, ancestor, head)
	if err != nil {
		slog.WarnContext(ctx, "cannot check whether the reviewed commit is in the new PR head; holding for a human",
			"component", "review", "ancestor", shortSHA(ancestor), "head", shortSHA(head), "err", err)
		return false
	}
	return yes
}

// reviewGateWired reports whether some ReviewsPR prompt in this repo routes into
// label AND is fed by another prompt — i.e. whether label is supposed to be
// reachable only through a review. False for a repo with no review step, which
// is what keeps the gate inert for every fleet that has not adopted one.
//
// The feeder check matters because the built-in review prompt is merged into
// every repo and always routes approve to loop/code-done. Without it the gate
// was wired fleet-wide, so a repo that never opted in (its code prompt has no
// ciPassLabel: loop/review) parked every automerge PR forever waiting for an
// approval nothing could produce (guettli/konmon issues #80-#82, PRs #84-#86).
func (r *Runner) reviewGateWired(label string) bool {
	if label == "" {
		return false
	}
	for _, p := range r.Repo.Prompts {
		if !p.ReviewsPR {
			continue
		}
		if len(config.FeedersOf(r.Repo.Prompts, p)) == 0 {
			continue
		}
		for _, target := range p.Routes {
			if target == label {
				return true
			}
		}
	}
	return false
}

// reviewGateBlocks reports whether merging this issue's open PR would merge
// something no reviewer approved, and why.
//
// Both documented review bypasses are preserved by construction, not by a
// special case: the `code` prompt's `no-change` route leaves no PR at all (so
// pollAutoMergeOne never reaches the gate), and a PR that merged while the CI
// gate waited is handled by the merged-PR branch that returns before it.
//
// The approval only counts for the PR and head commit it was recorded against
// (guettli/agentloop#1596). A head produced by the loop's own branch update
// re-binds it once, within a window and only if it still contains the reviewed
// commit (reviewApprovalAdvanceKey); any other new commit voids it.
func (r *Runner) reviewGateBlocks(ctx context.Context, p *config.Prompt, issue forges.Issue, pr *tracker.PR) (bool, string, error) {
	if !r.reviewGateWired(p.OutputLabel) {
		return false, "", nil
	}
	if hasLabel(issue, ReviewBlockedLabel) {
		return true, "the review lane is parked (" + ReviewBlockedLabel + "), so this PR has not been reviewed", nil
	}
	st := r.store(issue.Number)
	approved, ok, err := st.Get(reviewApprovedKey)
	if err != nil {
		return false, "", err
	}
	if !ok || strings.TrimSpace(approved) == "" {
		return true, "no review approval is recorded for this issue", nil
	}
	num, sha, bound := parseReviewApproval(approved)
	if !bound {
		return true, "the recorded review approval does not say which PR and commit it covers", nil
	}
	if num != pr.Number {
		return true, fmt.Sprintf("the review approved PR #%d, not this PR", num), nil
	}
	if pr.HeadSHA == "" {
		return true, "the PR's head commit is unknown, so the approval cannot be checked against it", nil
	}
	adv, advOK := readApprovalAdvance(st)
	if sha == pr.HeadSHA {
		return false, "", nil
	}
	// The head moved. The marker is consumed whatever the outcome: it covers
	// one loop-driven update, not every later push.
	if advOK {
		_ = st.Delete(reviewApprovalAdvanceKey)
	}
	if !advOK || adv.sha != sha || adv.seen != pr.HeadSHA || !r.isAncestor(ctx, sha, pr.HeadSHA) {
		return true, fmt.Sprintf("commits were pushed after the reviewed head %s", shortSHA(sha)), nil
	}
	if err := st.Set(reviewApprovedKey, rebindReviewApproval(approved, pr.HeadSHA)); err != nil {
		return false, "", err
	}
	slog.InfoContext(ctx, "review approval carried over to the head the loop's branch update produced",
		"component", "review", "issue", issue.Number, "pr", pr.Number,
		"from", shortSHA(sha), "to", shortSHA(pr.HeadSHA))
	return false, "", nil
}

// markReviewVerdictBooked records that this run's verdict has been counted, so
// a re-entered finishOne does not count it again.
func (r *Runner) markReviewVerdictBooked(ctx context.Context, n int, run string) {
	if run == "" {
		return
	}
	if err := r.store(n).Set(reviewVerdictRunKey, run); err != nil {
		slog.ErrorContext(ctx, "record review verdict run failed",
			"component", "review", "issue", n, "err", err)
	}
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
		// Treat a corrupt record as "no PR recorded" rather than returning an
		// error: every caller is on a terminal transition, and an error there
		// re-runs finishOne every tick forever with the issue stuck in
		// InProcessLabel and no escalation.
		slog.Warn("stored code PR number is not a number; ignoring",
			"component", "review", "issue", n, "value", v)
		return 0, nil
	}
	return num, nil
}

// reviewCommentBody prefixes the reviewer's verdict with the marker every
// comment agentloop itself writes carries. That is what keeps the review from
// being fed straight back to the coding agent: the comment is posted by the
// loop's own account, which is allowlisted, and filterNewFeedbackComments
// skips exactly the comments that start with this prefix.
//
// A watermark would be the alternative, but it would have to be read back
// through the forge mirror immediately after the write — and the mirror's
// comment buckets are keyed by kind, so a just-posted PR comment is not
// reliably visible to the very next read. The prefix needs no read at all.
func reviewCommentBody(p *config.Prompt, body string) string {
	return fmt.Sprintf("%s %s review\n\n%s", agentloopCommentPrefix, p.Name, body)
}
