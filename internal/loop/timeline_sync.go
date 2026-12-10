package loop

import (
	"context"
	"fmt"
	"time"

	forges "github.com/git-pkgs/forge"

	"github.com/guettli/agentloop/internal/config"
)

// syncTimelineSection upserts (or removes) the agentloop:timeline block on
// issue so its body reflects the current label-and-run history (#502), and
// since #900 also upserts the agentloop:ui-link block above the body so a
// reader of the forge issue can always jump to the agent's per-issue view.
// Applying both blocks here means the per-tick wait-state sweep gives every
// open issue a UI-link block, not just those that see a state transition.
// It is the single point that calls UpdateIssueBody for the timeline flow
// and never writes when nothing changed:
//
//   - The common no-events case (no events AND no existing block on the
//     already-loaded issue.Body) short-circuits without re-fetching.
//   - Otherwise the issue is re-fetched so a concurrent body edit since the
//     tick started is not clobbered, and the write is skipped when the
//     desired body is byte-identical to the current one.
//
// A non-nil error is returned so callers can attach it to their per-issue
// error set; today refreshAndSummarize swallows it because the timeline is
// best-effort, but the contract leaves the choice to the caller.
func (r *Runner) syncTimelineSection(ctx context.Context, issue *forges.Issue) error {
	events, err := r.collectTimelineEvents(ctx, *issue)
	if err != nil {
		return fmt.Errorf("collect timeline events: %w", err)
	}
	segs := BuildTimeline(events, r.timelineNow(*issue), config.NewLabelSets(r.Repo.Prompts))
	if err := writeTimelineCache(r.metaDir(issue.Number), segs); err != nil {
		return fmt.Errorf("write timeline cache: %w", err)
	}
	// The wait-state note (#537, #591) and the timeline table share their
	// input (segs) and their chip vocabulary (renderWaitReason). Both are
	// written in the same UpdateIssueBody call so a reader never sees one
	// without the other.
	//
	// There is no len(segs)==0 short-circuit: per #591 the wait-state block
	// must exist on every open issue even before the first loop/* label is
	// set (a "won't process" note when no loop/* label is present, per
	// #625), so we always proceed to the body build. The newBody ==
	// issue.Body guard below still skips the forge write when nothing
	// actually changed.
	//
	// The agentloop:waiting block (waiting.go) is upserted earlier in the
	// tick when a "Depends on" link is unmet. Its listed issue numbers are
	// the cheap signal we use to specialise the generic WaitForAgent chip
	// into the "waiting for depends-on issue #N" wording listed in #537 —
	// naming the blocking issue(s) so the reader can click straight through
	// on the auto-linked reference (#862) — without the timeline classifier
	// having to know about cross-issue state.
	//
	// hasLoopLabel lets renderWaitStateNote distinguish a truly unclassified
	// issue (no loop/* label — a human still has to add one) from the brief
	// race where a loop/* label is set but the timeline hasn't been rebuilt
	// yet (#625).
	//
	// authorAllowed pins the "won't process because the author is not in the
	// usernames allowlist" wording for issues filed by strangers (#872): a
	// loop label added later cannot change the author verdict, so the note
	// must name the real reason instead of the misleading "no loop/… label"
	// text.
	waitingDeps := parseWaitingSectionDeps(issue.Body)
	open := issue.State != "closed"
	hasLoopLabel := len(loopLabels(*issue)) > 0
	authorAllowed := r.authorAllowed(*issue)
	// Loop-wide cooldown (#916): when the loop is parked in a rate-limit or
	// auth cooldown, the top-of-body chip names the pause reason directly so
	// the reader does not have to hunt through comments for the "resumes at
	// …" note. Read errors are best-effort — a corrupt file must not blank
	// the block, so we fall back to no-cooldown and let the timeline-derived
	// chip render as normal.
	cd := r.effectiveCooldown(ctx)
	// An issue queued behind a parked review lane is waiting too, but on nothing
	// the loop-wide cooldown knows about — the park deliberately leaves dispatch
	// alone so coding continues (issue #1411). Only the issues actually carrying
	// the marker get the chip, and only when no real cooldown is in effect: a
	// fleet-wide pause outranks one lane's.
	if cd.Until.IsZero() && hasLabel(*issue, ReviewBlockedLabel) {
		cd = r.effectiveReviewerHold(ctx)
	}
	// Force-top ui-link first so applyWaitStateNote's own force-top lands the
	// wait-state block above it — the settled order is wait-state → ui-link →
	// body → timeline (#900). Doing both blocks in one pass keeps the write
	// idempotent: on a steady-state tick newBody == issue.Body and no
	// UpdateIssueBody call is made.
	newBody := forceTopManagedSection(issue.Body, uiLinkMarker, renderUILinkSection(r.Repo.Name, issue.Number))
	newBody = applyWaitStateNote(newBody, segs, waitingDeps, open, hasLoopLabel, authorAllowed, cd)
	// The coalesced run-status ledger (#1177) is upserted alongside the
	// timeline as another bottom block (it settles adjacent to the timeline).
	// Like the timeline it is a pure function of stored state — the ledger only
	// changes when a real transient event is posted (postRunStatus) — so a
	// steady-state tick still produces a byte-identical body (no #665 churn),
	// and an empty ledger strips the block so a healthy issue shows nothing.
	newBody = applyRunStatusSection(newBody, r.loadRunStatus(issue.Number))
	newBody = applyTimelineSection(newBody, segs, open, r.Repo.Name, issue.Number)
	// Once the issue has left the plan stage, neutralise any stale "answer them
	// in the AgentLoop UI" summary in a plan block so a code-done issue does not
	// advertise a dead answer-link (issue #1001). Self-heals existing issues on
	// the next sweep; idempotent once the summary is neutral.
	newBody = r.applyStalePlanQuestions(newBody, *issue)
	if newBody == issue.Body {
		return nil
	}
	if err := r.Tracker.UpdateIssueBody(ctx, issue.Number, newBody); err != nil {
		return err
	}
	issue.Body = newBody
	return nil
}

// timelineNow returns the "now" the trailing segment should terminate at.
// Closed issues pin to their ClosedAt so the timeline does not keep growing
// after the issue is done; open issues use the runner's clock so the trailing
// segment keeps extending until something happens.
func (r *Runner) timelineNow(issue forges.Issue) time.Time {
	if issue.ClosedAt != nil && !issue.ClosedAt.IsZero() {
		// BuildTimeline already terminates on the EventIssueClosed inside
		// the event slice, so a zero "now" suppresses the (redundant)
		// synthetic terminator — using the explicit close time twice would
		// just duplicate the last segment.
		return time.Time{}
	}
	return r.now()
}
