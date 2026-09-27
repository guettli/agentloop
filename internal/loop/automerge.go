package loop

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	forges "github.com/git-pkgs/forge"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/clone"
	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/gitcred"
	"github.com/guettli/agentloop/internal/lock"
	"github.com/guettli/agentloop/internal/tracker"
)

// issueBranchPrefix is the prefix for issue-driven PR branch names.
// PRs with this prefix have a backing issue with the same number.
const issueBranchPrefix = "issue-"

// codePRNumber extracts the issue number from an "issue-<N>" or "issue-<N>-<slug>" branch.
// Returns (0, false) for any other shape.
func codePRNumber(branch string) (int, bool) {
	if !strings.HasPrefix(branch, issueBranchPrefix) {
		return 0, false
	}
	rest := branch[len(issueBranchPrefix):]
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

// pollAutoMerge drives the per-PR "carry to merged" flow plus the
// self-healing review-mode behaviour for the prompt's OutputLabel issues.
//
// On each tick for every issue carrying p.OutputLabel:
//   - If the PR is already merged, the issue is treated as terminal (and any
//     stale WaitingForReviewLabel is cleared from the PR).
//   - If the open-PR sweep finds nothing but the issue is still open, a
//     merged-PR safety net (reconcileStrandedMergedPR) closes the issue when
//     the forge's "Closes #N" auto-close did not fire (issue #893).
//   - CI failing on the open PR resumes the same acpx session to fix it
//     (shared with the CI-gate relaunch path, bounded by MaxCIFixes).
//   - Mergeability == MergeableNo (a definite conflict with base) resumes
//     the session with a "merge base in, resolve, push" instruction
//     (bounded by MaxConflictFixes, then escalates to NeedSupervisor).
//   - Mergeability == MergeableUnknown (the forge has not yet computed
//     mergeability — GitHub returns null while it runs the calculation in
//     the background) is a no-op: the next tick re-polls and we act on the
//     resolved value then. Treating UNKNOWN as "not mergeable" would burn a
//     conflict-fix attempt on a phantom conflict.
//   - CI green AND Mergeability == MergeableYes AND MergeStateStatus == BEHIND
//     AND the AutoMergeLabel marker is on the PR: the branch is out of date
//     with base, so a strict required-status-checks ruleset would 405 the
//     merge until it is updated (issue #970). The loop updates the PR branch
//     (forge-side update-branch, or by resuming the agent to merge base in)
//     and lets the next tick re-poll CI and merge.
//   - CI green AND Mergeability == MergeableYes AND the AutoMergeLabel
//     marker is on the PR: the loop presses Merge via the forge API. A 405
//     branch-protection rule violation the loop cannot satisfy on its own
//     is treated as terminal-for-now — logged once, the PR flagged for a
//     human — rather than a retryable error re-fired every tick (issue #970).
//   - CI green AND Mergeability == MergeableYes AND no AutoMergeLabel
//     marker: the loop sets WaitingForReviewLabel on the PR (idempotent)
//     and leaves the issue at OutputLabel for the human to review.
//
// Any time the loop re-engages (CI fix, conflict fix) the WaitingForReviewLabel
// is cleared so it never claims a PR is ready while agentloop is still working
// on it.
func (r *Runner) pollAutoMerge(ctx context.Context, p *config.Prompt) error {
	issues, err := r.Tracker.ListIssuesByLabel(ctx, p.OutputLabel, false)
	if err != nil {
		if limited, reset, kind := tracker.IsRateLimitDetail(err); limited {
			r.noteForgeRateLimit(p.Name, 0, "list issues", reset, kind)
			return nil
		}
		return err
	}
	issues = r.filterByPRHints(issues)
	// Prefetch CI verdict + mergeability for every issue's recorded PR in
	// one GraphQL call (issue #557). The per-issue handler consults the
	// stash; a missing entry (PR opened mid-tick, non-GitHub forge, batch
	// error) falls back to the per-PR GetPR + GetCIStatus pair so this
	// broad scan stays correct.
	r.prefetchedPRStatus = r.batchPrefetchPRStatus(ctx, p, issues)
	defer func() { r.prefetchedPRStatus = nil }()
	var errs []error
	for _, issue := range issues {
		if hasLabel(issue, SupervisorLabel) {
			continue
		}
		if err := r.pollAutoMergeOne(ctx, p, issue); err != nil {
			if limited, reset, kind := tracker.IsRateLimitDetail(err); limited {
				r.noteForgeRateLimit(p.Name, issue.Number, "auto-merge poll", reset, kind)
				// Surface the wait inside the agentloop summary block so the
				// issue owner can tell that progress is paused on a quota
				// wait rather than a silent failure (issue #486).
				r.refreshAndSummarize(ctx, issue.Number)
				// Skip the rest of this prompt's issues this tick:
				// rate-limit is process-global, not per-issue, so the next
				// FindPRByBranchPrefix / GetPR call will hit it too.
				break
			}
			errs = append(errs, fmt.Errorf("issue %d: %w", issue.Number, err))
		}
	}
	return errors.Join(errs...)
}

func (r *Runner) pollAutoMergeOne(ctx context.Context, p *config.Prompt, issue forges.Issue) error {
	prefix := fmt.Sprintf("issue-%d-", issue.Number)
	found, err := r.Tracker.FindPRByBranchPrefix(ctx, prefix)
	if err != nil {
		return err
	}
	if found == nil {
		// No open PR for this issue's branch prefix. Two cases:
		//   - Issue already closed: the forge's "Closes #N" auto-close (or an
		//     earlier tick's closeMergedIssue) already reconciled it; nothing
		//     to do.
		//   - Issue still open: either the code PR has not been opened yet, or
		//     it merged out-of-band and the forge's "Closes #N" linkage did
		//     not fire (Forgejo/Gitea, edited PR body, cross-repo linkage,
		//     ...). Fall through to the merged-PR safety net so an issue does
		//     not stay stranded at OutputLabel forever (issue #893).
		if issue.State != "open" {
			return nil
		}
		return r.reconcileStrandedMergedPR(ctx, issue, prefix)
	}
	detail, err := r.getPRDetailPrefetched(ctx, found.Number)
	if err != nil {
		return err
	}
	if detail.Merged || detail.State == "merged" {
		// The PR has merged (by agentloop on an earlier tick, or by a human).
		// Clear any stale waiting-for-review marker and close the issue
		// ourselves — see closeMergedIssue for why we don't rely on "Closes #N".
		if err := r.clearWaitingForReview(ctx, p, detail); err != nil {
			return err
		}
		return r.closeMergedIssue(ctx, issue, detail)
	}

	// Stacked-PR retarget (issue #293): if detail.Base names a branch that no
	// longer corresponds to an open PR, the parent has merged into the base
	// branch (or been closed without merging) and the dependent is stranded
	// against a stale base. Move the base back to the configured head branch
	// and let the next tick handle the forward-merge through the existing
	// UNKNOWN-mergeability / conflict-fix path. A successful retarget (or a
	// budget-exhausted escalation) signals "handled this tick" via the bool
	// so we short-circuit before touching syncAutoMergeLabel or the merge
	// decision — the next tick re-polls against the fresh state.
	handled, err := r.retargetStaleStackedPR(ctx, p, issue, detail)
	if err != nil {
		return err
	}
	if handled {
		return nil
	}

	// Mirror the issue's auto-merge opt-in onto the open PR so the marker is
	// visible and canonical on the PR itself, not only inferred from the issue
	// at merge time. Runs for every open PR (even while CI is pending) and is
	// idempotent.
	if err := r.syncAutoMergeLabel(ctx, p, issue, detail); err != nil {
		return err
	}

	status, err := r.getCIStatusPrefetched(ctx, found.Number, found.Head, found.HeadSHA)
	if err != nil {
		return err
	}
	if err := recordCodePRCIStatus(r.store(issue.Number), status); err != nil {
		return err
	}
	switch status {
	case tracker.CIStatusFailure:
		r.stats.ciFailed++
		if err := r.clearWaitingForReview(ctx, p, detail); err != nil {
			return err
		}
		until, err := r.getCooldown()
		if err != nil {
			return err
		}
		if r.now().Before(until) {
			return nil
		}
		return r.relaunchSession(ctx, p, issue, found, sessionRelaunchSpec{
			counterKey:  ciFixAttemptsKey,
			budget:      p.MaxCIFixes,
			budgetLabel: "CI-fix",
			body:        ciFixBody(found),
			noteTemplate: fmt.Sprintf("agentloop: CI failed on PR #%d; resuming acpx session to fix",
				found.Number),
			statBumpRelaunched: func() { r.stats.ciRelaunched++ },
		})
	case tracker.CIStatusPending:
		return nil // wait
	case tracker.CIStatusSuccess:
		// proceed below
	default:
		return fmt.Errorf("unknown CI status %q for PR #%d", status, found.Number)
	}

	st := r.store(issue.Number)
	switch detail.Mergeability {
	case tracker.MergeableUnknown:
		// GitHub computes mergeability asynchronously and reports null
		// while the calculation runs. Treating UNKNOWN as "in conflict"
		// on the very first observation would resume the agent to fix a
		// phantom conflict, so the default is to wait and re-poll.
		//
		// But GitHub may never recompute mergeability for a PR behind a
		// fast-moving base — issue #274 — leaving the PR wedged forever.
		// After p.MaxUnknownMergeabilityPolls consecutive UNKNOWN ticks
		// the loop nudges the PR by resuming the agent to merge base
		// into the PR branch and push: the resulting commit forces a
		// forge-side mergeability recompute, and on a real conflict the
		// agent resolves it as it would for a definite MergeableNo.
		count, err := readCounter(st, unknownMergeabilityCountKey)
		if err != nil {
			return err
		}
		count++
		if err := st.Set(unknownMergeabilityCountKey, strconv.Itoa(count)); err != nil {
			return err
		}
		if p.MaxUnknownMergeabilityPolls <= 0 || count < p.MaxUnknownMergeabilityPolls {
			return nil
		}
		// Fall through: treat persistent UNKNOWN as MergeableNo to break
		// the stall (the agent's merge-base-in push doubles as the
		// recompute nudge GitHub would otherwise never trigger).
		fallthrough
	case tracker.MergeableNo:
		_ = st.Delete(unknownMergeabilityCountKey)
		if err := r.clearWaitingForReview(ctx, p, detail); err != nil {
			return err
		}
		until, err := r.getCooldown()
		if err != nil {
			return err
		}
		if r.now().Before(until) {
			return nil
		}
		return r.relaunchSession(ctx, p, issue, found, sessionRelaunchSpec{
			counterKey:  conflictFixAttemptsKey,
			budget:      p.MaxConflictFixes,
			budgetLabel: "conflict-fix",
			body:        conflictFixBody(found, detail.Base),
			noteTemplate: fmt.Sprintf("agentloop: PR #%d has a merge conflict (or stuck UNKNOWN mergeability); resuming acpx session to resolve",
				found.Number),
			statBumpRelaunched: func() { r.stats.mergeConflictFixes++ },
		})
	case tracker.MergeableYes:
		_ = st.Delete(unknownMergeabilityCountKey)
		// The PR has reached a mergeable state, so any previous conflict has
		// been resolved successfully. Clear the conflict-fix budget so a
		// future base-branch advance that creates a fresh conflict gets its
		// own MaxConflictFixes attempts instead of inheriting the lifetime
		// count from the previous conflict (issue #524).
		_ = st.Delete(conflictFixAttemptsKey)
		// fall through to the merge / set-waiting-for-review decision
	default:
		return fmt.Errorf("unknown mergeability %q for PR #%d", detail.Mergeability, found.Number)
	}

	// Merge-order gate (issue #293): a stacked PR must never be merged before
	// its parent. detail.Base differs from the configured head branch only
	// when this PR was opened against another open PR's branch; if such a
	// parent is still open, defer this decision to a later tick. The
	// retargetStaleStackedPR call above has already moved the base back to
	// HeadBranch if the parent merged, so reaching this point with a
	// non-default base means the parent is genuinely still open.
	parentOpen, err := r.stackedPRParentIsOpen(ctx, detail)
	if err != nil {
		return err
	}
	if parentOpen {
		return nil
	}

	// CI green + MergeableYes. Decide between merging and flagging for review.
	// The opt-in marker may live on the PR (the agentloop-native flow, where a
	// human or the agent labels the PR) OR on the issue, so an operator can mark
	// an issue "auto-merge" once, up front, and have it carry through the loop/*
	// state machine to the eventual code PR.
	optedIn := slices.Contains(detail.Labels, p.AutoMergeLabel) || hasLabel(issue, p.AutoMergeLabel)
	if p.AutoMergeLabel == "" || !optedIn {
		return r.setWaitingForReview(ctx, p, detail)
	}

	// A PR that is mergeable but BEHIND its base cannot be merged under a
	// strict required-status-checks ruleset: GitHub demands the required check
	// pass on the *merged* state and reports it "expected" until the branch is
	// updated, so a merge here would 405 every tick with no progress (issue
	// #970). Update the branch (forge-side, or by resuming the agent to merge
	// base in) and let the next tick re-poll CI and merge.
	if detail.MergeStateStatus == tracker.MergeStateBehind {
		return r.updateBranchBehind(ctx, p, issue, found, detail)
	}

	// A prior merge attempt hit a branch-protection ruleset the loop cannot
	// satisfy on its own (issue #970). That state does not change until the PR
	// head does, so skip the doomed re-merge — the block is keyed on the head
	// SHA — and keep the PR flagged for a human until a new commit or branch
	// update lands.
	blocked, _, err := st.Get(mergeBlockedSHAKey)
	if err != nil {
		return err
	}
	if blocked != "" && found.HeadSHA != "" && blocked == found.HeadSHA {
		return r.setWaitingForReview(ctx, p, detail)
	}

	if err := r.Tracker.MergePR(ctx, detail.Number, p.MergeMethod); err != nil {
		if tracker.IsMergeRuleViolation(err) {
			return r.handleMergeRuleViolation(ctx, p, issue, found, detail)
		}
		return fmt.Errorf("merge PR #%d: %w", detail.Number, err)
	}
	_ = st.Delete(mergeBlockedSHAKey)
	r.stats.merged++
	if err := r.clearWaitingForReview(ctx, p, detail); err != nil {
		return err
	}
	return r.closeMergedIssue(ctx, issue, detail)
}

// pollAutoMergeForLabel is the label-driven auto-merge sweep. It lists open PRs
// carrying the auto-merge label, filters to agentloop-authored PRs without
// backing issues, and merges them when CI is green and mergeable.
//
// This path handles PRs that agentloop opened directly (like the fork-sync PR
// from #1391) without a backing OutputLabel issue.
func (r *Runner) pollAutoMergeForLabel(ctx context.Context, p *config.Prompt) error {
	prs, err := r.Tracker.ListPRsByLabel(ctx, p.AutoMergeLabel)
	if err != nil {
		if limited, reset, kind := tracker.IsRateLimitDetail(err); limited {
			r.noteForgeRateLimit(p.Name, 0, "list auto-merge PRs", reset, kind)
			return nil
		}
		return err
	}
	for _, pr := range prs {
		// Skip PRs with a backing issue (branch prefix matches issue-<N>-)
		// - those are handled by pollAutoMerge
		if _, ok := codePRNumber(pr.Head); ok {
			continue
		}
		// Check if PR was opened by agentloop
		isAgentloop, err := r.Tracker.PRAuthorIsAgentloop(ctx, &pr)
		if err != nil {
			// Log and continue on error - one bad PR shouldn't stop the sweep
			slog.WarnContext(ctx, "PRAuthorIsAgentloop failed",
				"component", "loop", "loop", r.Repo.Name, "pr", pr.Number, "err", err)
			continue
		}
		if !isAgentloop {
			continue
		}
		// Get PR detail for CI and mergeability check
		detail, err := r.getPRDetailPrefetched(ctx, pr.Number)
		if err != nil {
			slog.WarnContext(ctx, "getPRDetailPrefetched failed",
				"component", "loop", "loop", r.Repo.Name, "pr", pr.Number, "err", err)
			continue
		}
		if detail.State == "merged" || detail.Merged {
			// PR already merged - clear waiting-for-review and close issue if any
			// For PRs without backing issues, there's no issue to close
			_ = r.clearWaitingForReview(ctx, p, detail)
			continue
		}
		// Check CI status
		status, err := r.getCIStatusPrefetched(ctx, pr.Number, pr.Head, pr.HeadSHA)
		if err != nil {
			slog.WarnContext(ctx, "getCIStatusPrefetched failed",
				"component", "loop", "loop", r.Repo.Name, "pr", pr.Number, "err", err)
			continue
		}
		if status == tracker.CIStatusPending {
			continue // wait
		}
		if status == tracker.CIStatusFailure {
			// CI failed - don't merge, but don't fail the whole tick
			slog.InfoContext(ctx, "CI failed on auto-merge PR, skipping",
				"component", "loop", "loop", r.Repo.Name, "pr", pr.Number)
			continue
		}
		// CI is green, check mergeability
		switch detail.Mergeability {
		case tracker.MergeableNo:
			// Merge conflict - don't merge
			slog.InfoContext(ctx, "merge conflict on auto-merge PR, skipping",
				"component", "loop", "loop", r.Repo.Name, "pr", pr.Number)
			continue
		case tracker.MergeableUnknown:
			continue // wait
		case tracker.MergeableYes:
			// Proceed to merge
		default:
			slog.WarnContext(ctx, "unknown mergeability",
				"component", "loop", "loop", r.Repo.Name, "pr", pr.Number, "mergeability", detail.Mergeability)
			continue
		}
		// Merge-order gate: stacked PRs must not be merged before parent
		if detail.Base != r.Repo.Config.HeadBranch {
			// This is a stacked PR - check if parent is still open
			parentOpen, err := r.stackedPRParentIsOpen(ctx, detail)
			if err != nil {
				slog.WarnContext(ctx, "stackedPRParentIsOpen failed",
					"component", "loop", "loop", r.Repo.Name, "pr", pr.Number, "err", err)
				continue
			}
			if parentOpen {
				continue // wait for parent
			}
		}
		// Check behind base
		if detail.MergeStateStatus == tracker.MergeStateBehind {
			// Update branch behind base
			_ = r.clearWaitingForReview(ctx, p, detail)
			err := r.Tracker.UpdatePRBranch(ctx, detail.Number)
			if err != nil {
				slog.InfoContext(ctx, "update branch behind base failed",
					"component", "loop", "loop", r.Repo.Name, "pr", pr.Number, "err", err)
			}
			continue
		}
		// Check if merge is blocked
		st := r.store(pr.Number)
		blocked, _, err := st.Get(mergeBlockedSHAKey)
		if err != nil {
			slog.WarnContext(ctx, "st.Get failed",
				"component", "loop", "loop", r.Repo.Name, "pr", pr.Number, "err", err)
			continue
		}
		if blocked != "" && pr.HeadSHA != "" && blocked == pr.HeadSHA {
			// Blocked by branch protection - set waiting for review
			_ = r.setWaitingForReview(ctx, p, detail)
			continue
		}
		// Attempt merge
		if err := r.Tracker.MergePR(ctx, detail.Number, p.MergeMethod); err != nil {
			if tracker.IsMergeRuleViolation(err) {
				// Record the block keyed on head SHA
				if err := st.Set(mergeBlockedSHAKey, pr.HeadSHA); err != nil {
					slog.WarnContext(ctx, "st.Set failed",
						"component", "loop", "loop", r.Repo.Name, "pr", pr.Number, "err", err)
				}
				_ = r.setWaitingForReview(ctx, p, detail)
				// Log and continue - one blocked PR shouldn't stop the sweep
				slog.InfoContext(ctx, "merge blocked by branch protection",
					"component", "loop", "loop", r.Repo.Name, "pr", pr.Number)
				continue
			}
			slog.ErrorContext(ctx, "merge failed",
				"component", "loop", "loop", r.Repo.Name, "pr", pr.Number, "err", err)
			continue
		}
		_ = st.Delete(mergeBlockedSHAKey)
		r.stats.merged++
		_ = r.clearWaitingForReview(ctx, p, detail)
	}
	return nil
}

// updateBranchBehind heals a PR that is mergeable but behind its base (issue
// #970). It first tries the cheap forge-side update-branch; if the forge has no
// such endpoint (or it fails for a non-rate-limit reason) it falls back to
// resuming the agent to merge the base branch in and push, exactly as the
// conflict-fix path does. Either way the next tick re-polls CI against the
// refreshed head and merges once it is green and up to date — instead of
// re-firing a doomed merge every tick.
func (r *Runner) updateBranchBehind(ctx context.Context, p *config.Prompt, issue forges.Issue, found *tracker.PR, detail *tracker.PRDetail) error {
	// Clear any stale waiting-for-review marker while we heal the branch.
	if err := r.clearWaitingForReview(ctx, p, detail); err != nil {
		return err
	}
	err := r.Tracker.UpdatePRBranch(ctx, detail.Number)
	if err == nil {
		slog.InfoContext(ctx, "updated PR branch behind base",
			"component", "loop", "loop", r.Repo.Name, "issue", issue.Number, "pr", detail.Number)
		note := fmt.Sprintf(
			"agentloop: PR #%d was behind `%s`; updated its branch with the base so the required checks re-run on the merged state. agentloop will merge once CI is green again.",
			detail.Number, detail.Base)
		return r.Tracker.CreateComment(ctx, issue.Number, note)
	}
	// A rate-limit hit degrades to "wait next tick" via the poll loop's
	// per-issue rate-limit catch — return it unwrapped so IsRateLimitDetail
	// still recognises it.
	if limited, _, _ := tracker.IsRateLimitDetail(err); limited {
		return err
	}
	// No forge-side update-branch (or it failed): resume the agent to merge the
	// base in and push, sharing the conflict-fix budget and merge-fix lane.
	until, cerr := r.getCooldown()
	if cerr != nil {
		return cerr
	}
	if r.now().Before(until) {
		return nil
	}
	slog.InfoContext(ctx, "forge update-branch unavailable; resuming agent to merge base in",
		"component", "loop", "loop", r.Repo.Name, "issue", issue.Number, "pr", detail.Number, "err", err)
	return r.relaunchSession(ctx, p, issue, found, sessionRelaunchSpec{
		counterKey:  conflictFixAttemptsKey,
		budget:      p.MaxConflictFixes,
		budgetLabel: "conflict-fix",
		body:        conflictFixBody(found, detail.Base),
		noteTemplate: fmt.Sprintf("agentloop: PR #%d is behind %s and the forge cannot update its branch automatically; resuming acpx session to merge base in",
			found.Number, detail.Base),
		statBumpRelaunched: func() { r.stats.mergeConflictFixes++ },
	})
}

// handleMergeRuleViolation records a terminal-for-now block after MergePR hit a
// branch-protection ruleset the loop cannot satisfy on its own — a 405 rule
// violation such as a strict required-status-checks policy or a required review
// that has not landed (issue #970). Retrying is pointless (the state does not
// change on its own) and each attempt logs an ERROR and spends REST quota, so
// the block is recorded (keyed on the current head SHA), logged once at WARN,
// and the PR is flagged for human review. A new commit or branch update changes
// the head SHA and lets a later tick retry the merge.
func (r *Runner) handleMergeRuleViolation(ctx context.Context, p *config.Prompt, issue forges.Issue, found *tracker.PR, detail *tracker.PRDetail) error {
	st := r.store(issue.Number)
	already, hadMarker, err := st.Get(mergeBlockedSHAKey)
	if err != nil {
		return err
	}
	if err := st.Set(mergeBlockedSHAKey, found.HeadSHA); err != nil {
		return err
	}
	if err := r.setWaitingForReview(ctx, p, detail); err != nil {
		return err
	}
	// Log and comment only on the first observation for this head SHA so a
	// permanently-blocked PR does not spam the log or the issue every tick.
	if hadMarker && already == found.HeadSHA {
		return nil
	}
	slog.WarnContext(ctx, "auto-merge blocked by a branch-protection ruleset; waiting for a human",
		"component", "loop", "loop", r.Repo.Name, "issue", issue.Number, "pr", detail.Number, "head", found.HeadSHA)
	note := fmt.Sprintf(
		"agentloop: cannot auto-merge PR #%d — the forge rejected the merge with a branch-protection rule violation (405) that agentloop cannot satisfy on its own (e.g. a required review, or a check that must pass on the merged state). Leaving it for a human to merge; agentloop will retry automatically after the next commit or branch update.",
		detail.Number)
	return r.Tracker.CreateComment(ctx, issue.Number, note)
}

// stackedPRParentIsOpen reports whether detail belongs to a stacked PR whose
// parent — the PR whose head branch is detail.Base — is still open. The
// auto-merge gate uses this to defer merging a child until its parent has
// landed. Returns false (with no error) for non-stacked PRs (those whose
// base matches the configured head branch) and for stacked PRs whose parent
// is already gone (those should already have been retargeted by
// retargetStaleStackedPR earlier in the same tick).
func (r *Runner) stackedPRParentIsOpen(ctx context.Context, detail *tracker.PRDetail) (bool, error) {
	base := r.Repo.Config.HeadBranch
	if detail.Base == "" || detail.Base == base {
		return false, nil
	}
	candidate, err := r.Tracker.FindPRByBranchPrefix(ctx, detail.Base)
	if err != nil {
		return false, err
	}
	// The prefix lookup may collide with a longer branch name that happens
	// to start with the same prefix. Verify the head matches exactly so a
	// "issue-12-foo" sibling does not get mistaken for "issue-12".
	return candidate != nil && candidate.Head == detail.Base, nil
}

// retargetStaleStackedPR detects a stacked PR whose parent branch is no
// longer attached to an open PR and rewrites detail.Base to the configured
// head branch. The first return value is "handled": true means the caller
// must skip the rest of this tick's pollAutoMergeOne work for this issue —
// either the retarget actually succeeded (the forge will recompute
// mergeability from scratch, so the next tick re-polls against fresh state)
// or the retarget budget was exhausted and the issue has been escalated to
// NeedSupervisor. After a successful retarget the forward-merge happens
// through the existing UNKNOWN-mergeability / conflict-fix path on
// subsequent ticks.
//
// A failed UpdatePRBase bumps the retarget budget so a forge that keeps
// rejecting the edit (e.g. branch protection forbids the new base) escalates
// to NeedSupervisor instead of thrashing every tick.
func (r *Runner) retargetStaleStackedPR(ctx context.Context, p *config.Prompt, issue forges.Issue, detail *tracker.PRDetail) (bool, error) {
	base := r.Repo.Config.HeadBranch
	if detail.Base == "" || detail.Base == base {
		return false, nil
	}
	candidate, err := r.Tracker.FindPRByBranchPrefix(ctx, detail.Base)
	if err != nil {
		return false, err
	}
	if candidate != nil && candidate.Head == detail.Base {
		// Parent PR still open: not stale, leave alone.
		return false, nil
	}
	// Parent PR is not among open PRs: it merged into base or was closed
	// without merging. Either way, the dependent's base is stale.
	oldBase := detail.Base
	st := r.store(issue.Number)
	attempts, err := readCounter(st, retargetAttemptsKey)
	if err != nil {
		return false, err
	}
	if attempts >= maxRetargetAttempts {
		// "Handled" via escalation: SupervisorLabel is now set on the
		// issue. Return true so pollAutoMergeOne stops here on this tick.
		return true, r.fail(ctx, issue, fmt.Sprintf(
			"agentloop: PR #%d retarget budget exhausted (%d/%d) — base branch %q is gone but the forge will not accept a retarget back to %q.",
			detail.Number, attempts, maxRetargetAttempts, oldBase, base))
	}
	if err := r.Tracker.UpdatePRBase(ctx, detail.Number, base); err != nil {
		// Record the attempt and let the next tick try again. Returning
		// the forge error would surface a per-issue failure in the tick
		// summary, which is too noisy for a retry-this-tick situation.
		slog.ErrorContext(ctx, "update PR base failed",
			"component", "loop", "loop", r.Repo.Name, "issue", issue.Number,
			"pr", detail.Number, "base", base, "err", err)
		if storeErr := st.Set(retargetAttemptsKey, strconv.Itoa(attempts+1)); storeErr != nil {
			return false, storeErr
		}
		return false, nil
	}
	// Reflect the new base locally so the rest of pollAutoMergeOne (if the
	// caller chose to continue) sees the post-retarget state without an
	// extra GetPR round-trip.
	detail.Base = base
	_ = st.Delete(retargetAttemptsKey)
	_ = st.Delete(stackParentKey)
	if err := r.clearWaitingForReview(ctx, p, detail); err != nil {
		return false, err
	}
	note := fmt.Sprintf(
		"agentloop: parent branch `%s` for PR #%d is no longer open; retargeting the PR base to `%s`. agentloop will forward-merge the new base on subsequent ticks.",
		oldBase, detail.Number, base)
	if err := r.Tracker.CreateComment(ctx, issue.Number, note); err != nil {
		return false, err
	}
	r.stats.stackRetargeted++
	return true, nil
}

// reconcileStrandedMergedPR is the safety net for a still-open OutputLabel
// issue whose code PR is not in the open-PR listing: it looks for a merged PR
// under the same branch prefix and, if one exists, closes the issue via
// closeMergedIssue. The open-PR sweep (FindPRByBranchPrefix) never sees a
// merged PR — the forge lists only open PRs, and the branch is usually gone
// after merge — so without this fallback an issue whose forge auto-close did
// not fire (Forgejo/Gitea, edited PR body, cross-repo linkage) would sit at
// OutputLabel forever (issue #893).
//
// A PR closed *without* merging is deliberately ignored: the human closed it
// on purpose, and reopening the loop is a separate concern. A merged PR
// returned from GetPR whose Merged flag is false is defensively skipped to
// tolerate a forge that reports a State=merged filter loosely.
func (r *Runner) reconcileStrandedMergedPR(ctx context.Context, issue forges.Issue, prefix string) error {
	merged, err := r.Tracker.FindMergedPRByBranchPrefix(ctx, prefix)
	if err != nil {
		return err
	}
	if merged == nil {
		return nil
	}
	detail, err := r.Tracker.GetPR(ctx, merged.Number)
	if err != nil {
		return err
	}
	if !detail.Merged && detail.State != "merged" {
		return nil
	}
	return r.closeMergedIssue(ctx, issue, detail)
}

// closeMergedIssue closes the issue whose PR has merged and leaves a comment
// linking the PR. agentloop owns this terminal transition rather than relying
// on a "Closes #N" linkage in the PR body: the agent may omit it, and
// Forgejo/Gitea (e.g. the Codeberg-hosted repos) do not reliably auto-close an
// issue from a merge. Idempotent — an already-closed issue is skipped, so the
// per-tick rescan of OutputLabel issues (which includes closed ones) neither
// re-comments nor re-closes.
func (r *Runner) closeMergedIssue(ctx context.Context, issue forges.Issue, detail *tracker.PRDetail) error {
	if issue.State == "closed" {
		return nil
	}
	link := fmt.Sprintf("PR #%d", detail.Number)
	if detail.HTMLURL != "" {
		link = detail.HTMLURL
	}
	note := fmt.Sprintf("agentloop: closing this issue — its pull request (%s) has been merged.", link)
	if err := r.Tracker.CreateComment(ctx, issue.Number, note); err != nil {
		return err
	}
	return r.Tracker.CloseIssue(ctx, issue.Number)
}

// sessionRelaunchSpec parameterises the shared "resume same acpx session
// with an injected fix instruction" path used by CI-fix and conflict-fix.
type sessionRelaunchSpec struct {
	counterKey         string
	budget             int
	budgetLabel        string
	body               string
	noteTemplate       string
	statBumpRelaunched func()
}

// relaunchSession resumes the same acpx session with the spec's fix
// instruction, moving the issue from p.OutputLabel back to p.InProcessLabel so
// the normal finish path picks the resumed run up on the next tick. The
// per-failure-mode budget is enforced via spec.counterKey + spec.budget; an
// exhausted budget escalates the issue to NeedSupervisor.
//
// Called from pollAutoMerge: the issue is in p.OutputLabel, so the clone may
// have been cleaned up — we re-seed it before resuming.
func (r *Runner) relaunchSession(ctx context.Context, p *config.Prompt, issue forges.Issue, pr *tracker.PR, spec sessionRelaunchSpec) error {
	n := issue.Number
	st := r.store(n)

	count, err := readCounter(st, spec.counterKey)
	if err != nil {
		return err
	}
	if spec.budget <= 0 || count >= spec.budget {
		return r.fail(ctx, issue, fmt.Sprintf(
			"agentloop: %s on PR #%d; %s budget exhausted (%d/%d).",
			spec.budgetLabel, pr.Number, spec.budgetLabel, count, spec.budget))
	}
	// Per-issue cost cap: stop resuming post-PR healing runs (conflict-fix /
	// issue-update / CI-fix) once the issue's cumulative spend has reached the
	// cap and hand it to a human instead (issue #976).
	if reached, spent, err := r.costCapReached(n); err != nil {
		return err
	} else if reached {
		r.stats.costCapped++
		return r.fail(ctx, issue, r.costCapNote(spent))
	}
	// Gate against the merge-fix lane: too many concurrent rebase/CI-fix
	// agents would all touch the same base branch at once, so hold the
	// relaunch when the lane is full and try again on the next tick.
	// Skipped when the issue is already marker-tagged (a previously-held
	// relaunch retrying within the same tick is part of the existing
	// lane occupancy, not a new occupant).
	if !r.isMergeFixActive(n) {
		active, err := r.countMergeFixActive(ctx, p)
		if err != nil {
			return err
		}
		if active >= p.MergeFixConcurrency {
			return nil
		}
	}
	ok, err := st.RateLimitOK(r.Repo.Config.RateLimitWindow, r.Repo.Config.RateLimitMax, r.now())
	if err != nil {
		return err
	}
	if !ok {
		return r.fail(ctx, issue, fmt.Sprintf(
			"agentloop: %s on PR #%d; per-issue start rate-limit exhausted.",
			spec.budgetLabel, pr.Number))
	}

	// The clone may have been cleaned up by the OutputLabel transition;
	// rebuild it from the shared cache before resuming. The PR's resolved
	// head SHA must be reachable in the clone after fetch — otherwise the
	// mirror is lagging and the relaunch would happen on a stale tree
	// (issue #449). On mirror lag the relaunch is held until the next tick.
	if err := r.ensureCloneAtSHA(ctx, n, pr.HeadSHA); err != nil {
		if isMirrorLag(err) {
			return nil
		}
		return err
	}
	if r.HelperCmd != "" {
		if err := gitcred.Install(ctx, r.cloneDir(n), r.workerHelper()); err != nil {
			return err
		}
	}
	if err := clone.ActivatePreCommit(ctx, r.cloneDir(n)); err != nil {
		return err
	}

	// Refresh the local checkout before resuming so the agent picks up any
	// commits that landed on base while the PR was being healed. A merge
	// conflict here is expected on the conflict-fix path — the agent will
	// handle it — so a sync failure does NOT short-circuit to NeedSupervisor.
	_ = r.syncBranch(ctx, r.cloneDir(n))

	prevRun := latestRunName(st)
	runDir, err := st.CreateRun(r.now())
	if err != nil {
		return err
	}
	currRun := filepath.Base(runDir)
	promptPath, err := writeRunPrompt(runDir, spec.body, issue)
	if err != nil {
		return err
	}

	// The session name is deterministic, so we can resume it even after
	// cleanup cleared the stored sessionKey. This is a post-PR healing run
	// (CI-fix / conflict-fix), so it uses the healing scope to start fresh
	// from the PR rather than resuming the full coding conversation.
	session := r.sessionName(n, healScope(p))
	info, err := r.dispatch(ctx, issueToAgent(issue), agent.StartSpec{
		Bin:         r.Bin,
		Config:      r.acpxFor(ctx, p, issue),
		CloneDir:    r.cloneDir(n),
		Session:     session,
		PromptPath:  promptPath,
		OutputPath:  filepath.Join(runDir, agent.OutputFile),
		StderrPath:  filepath.Join(runDir, agent.StderrFile),
		TimeoutSecs: promptTimeoutSecs(p),
	})
	if err != nil {
		return err
	}
	if err := lock.Write(r.lockPath(n), info); err != nil {
		return err
	}
	if err := st.Set(promptKey, p.Name); err != nil {
		return err
	}
	if err := st.Set(sessionKey, session); err != nil {
		return err
	}
	next := count + 1
	if err := st.Set(spec.counterKey, strconv.Itoa(next)); err != nil {
		return err
	}

	// Mark the relaunch as occupying the merge-fix lane (issue #274) BEFORE
	// the label move so start() sees the marker as soon as the issue lands
	// back in InProcessLabel and does not double-count it as a coding slot.
	if err := st.Set(mergeFixActiveKey, "1"); err != nil {
		return err
	}
	if err := r.Tracker.SetLabels(ctx, n, withLoopLabel(issue, p.InProcessLabel)); err != nil {
		return err
	}
	if spec.statBumpRelaunched != nil {
		spec.statBumpRelaunched()
	}
	note := fmt.Sprintf("%s (attempt %d/%d).", spec.noteTemplate, next, spec.budget)
	note = r.appendRunLinks(note, prevRun, currRun, n)
	if err := r.Tracker.CreateComment(ctx, n, note); err != nil {
		return err
	}
	r.refreshAndSummarize(ctx, n)
	return r.watchStartup(ctx, p, issue, info)
}

// setWaitingForReview adds p.WaitingForReviewLabel to the PR if it is
// configured and not already present. Idempotent: a PR that already carries
// the label is left alone (no stat bump, no API write).
func (r *Runner) setWaitingForReview(ctx context.Context, p *config.Prompt, detail *tracker.PRDetail) error {
	if p.WaitingForReviewLabel == "" {
		return nil
	}
	if slices.Contains(detail.Labels, p.WaitingForReviewLabel) {
		return nil
	}
	next := append([]string(nil), detail.Labels...)
	next = append(next, p.WaitingForReviewLabel)
	if err := r.Tracker.SetPRLabels(ctx, detail.Number, next); err != nil {
		return fmt.Errorf("set %q on PR #%d: %w", p.WaitingForReviewLabel, detail.Number, err)
	}
	r.stats.waitingForReview++
	return nil
}

// clearWaitingForReview removes p.WaitingForReviewLabel from the PR if it is
// currently present. Used whenever pollAutoMerge re-engages (CI fix, conflict
// fix, merge) so the label never claims a PR is ready when agentloop is still
// working on it.
func (r *Runner) clearWaitingForReview(ctx context.Context, p *config.Prompt, detail *tracker.PRDetail) error {
	if p.WaitingForReviewLabel == "" {
		return nil
	}
	if !slices.Contains(detail.Labels, p.WaitingForReviewLabel) {
		return nil
	}
	next := make([]string, 0, len(detail.Labels))
	for _, l := range detail.Labels {
		if l == p.WaitingForReviewLabel {
			continue
		}
		next = append(next, l)
	}
	if err := r.Tracker.SetPRLabels(ctx, detail.Number, next); err != nil {
		return fmt.Errorf("clear %q on PR #%d: %w", p.WaitingForReviewLabel, detail.Number, err)
	}
	return nil
}

// syncAutoMergeLabel mirrors the issue's AutoMergeLabel onto its PR so the
// opt-in marker becomes visible and canonical on the PR itself, rather than
// only being inferred from the originating issue at merge time. An operator who
// labels the issue "automerge" once, up front, gets that label carried onto the
// eventual code PR — which is also what a human sees in the PR list. Idempotent:
// a PR that already carries the label, or an issue that does not, is left alone
// with no API write. detail.Labels is updated in place so the rest of this
// tick's merge decision sees the freshly-synced label.
func (r *Runner) syncAutoMergeLabel(ctx context.Context, p *config.Prompt, issue forges.Issue, detail *tracker.PRDetail) error {
	if p.AutoMergeLabel == "" || !hasLabel(issue, p.AutoMergeLabel) {
		return nil
	}
	if slices.Contains(detail.Labels, p.AutoMergeLabel) {
		return nil
	}
	next := append([]string(nil), detail.Labels...)
	next = append(next, p.AutoMergeLabel)
	if err := r.Tracker.SetPRLabels(ctx, detail.Number, next); err != nil {
		return fmt.Errorf("sync %q onto PR #%d: %w", p.AutoMergeLabel, detail.Number, err)
	}
	detail.Labels = next
	return nil
}
