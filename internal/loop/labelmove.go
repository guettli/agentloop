package loop

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	forges "github.com/git-pkgs/forge"

	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/lock"
	"github.com/guettli/agentloop/internal/meta"
	"github.com/guettli/agentloop/internal/tracker"
)

// moveLoopLabel is the safe "move the issue to exactly one loop/* label"
// primitive for every transition that happens across an agent dispatch.
//
// A move rewrites the issue's FULL label set (see withLoopLabel), so computing
// it from the forges.Issue snapshot the tick listed minutes ago erases anything
// a human added in between. That is what happened on issue #1490: the
// maintainer added loop/code + automerge one second before pollPRFeedbackOne
// moved the issue to loop/plan-in-process from a stale snapshot, and the single
// SetLabels call wiped both — silently, so the issue stopped at loop/plan-done
// with nobody to tell (issue #1492).
//
// So: read the issue live first, decide what the fresh label set says, and only
// then write. A loop/* label that is another prompt's InputLabel is parked as a
// queued "answer & advance" handoff (the same meta key resolveMultiLoop uses);
// any other loop/* label that the move drops is named in a comment. Non-loop
// labels (automerge, Urgent, …) come from the fresh read, so they survive.
func (r *Runner) moveLoopLabel(ctx context.Context, p *config.Prompt, issue forges.Issue, target string) error {
	fresh, err := r.freshIssue(ctx, issue)
	if err != nil {
		return err
	}
	return r.writeLoopLabel(ctx, p, fresh, target, queueClobbered)
}

// clobberPolicy says what a move does with a loop/* label it would erase.
type clobberPolicy int

const (
	// queueClobbered parks another prompt's InputLabel as an "answer & advance"
	// handoff. Used by the moves that happen BEFORE a run (input -> in-process):
	// the run that is about to start is what applies the queue when it finishes.
	queueClobbered clobberPolicy = iota
	// noteClobbered only names the dropped label in a comment. Used by the
	// finish boundary: there is no run left to apply a queue, and the per-issue
	// cleanup that follows a finish clears the queue key anyway — so parking
	// there would promise a handoff that never happens.
	noteClobbered
)

// freshIssue returns a live read of the issue. A failed read fails the move:
// writing the full label set from the tick's snapshot instead is exactly the
// clobber this file exists to prevent, and every caller is safe to retry on the
// next tick (startOne re-dispatches, finishOne is re-entrant). The error keeps
// its forge cause, so a rate limit still reaches IsRateLimitDetail.
func (r *Runner) freshIssue(ctx context.Context, issue forges.Issue) (forges.Issue, error) {
	fresh, err := r.Tracker.GetIssueLive(ctx, issue.Number)
	if err != nil {
		return forges.Issue{}, fmt.Errorf("live read of issue %d before a loop/* move: %w", issue.Number, err)
	}
	return fresh, nil
}

// writeLoopLabel is moveLoopLabel from an already-fresh issue, for callers that
// had to consult the live label set before picking the target (finishOne). The
// policy decides whether a clobbered InputLabel can still be parked as a
// handoff or only reported.
//
// The comments explaining the move are posted only after SetLabels succeeded,
// so a failed write leaves no note describing a move that never happened, and
// the read-to-write window stays as short as possible.
func (r *Runner) writeLoopLabel(ctx context.Context, p *config.Prompt, fresh forges.Issue, target string, policy clobberPolicy) error {
	var notes []string
	for _, l := range r.clobberedLoopLabels(p, fresh, target) {
		if next := r.promptByInputLabel(l); policy == queueClobbered && next != nil && (p == nil || next.Name != p.Name) {
			note, err := r.parkQueuedLabel(p, fresh.Number, l)
			if err != nil {
				return err
			}
			if note != "" {
				notes = append(notes, note)
			}
			continue
		}
		// Nothing can be queued for this label: it is no prompt's InputLabel, it
		// is this prompt's own, or the caller is past the point where a queue
		// could still fire. The move still proceeds — the next tick's
		// resolveMultiLoop sorts out whatever shape remains — but the drop is
		// named so it is never silent.
		if r.stats != nil {
			r.stats.labelDropNoted++
		}
		notes = append(notes, fmt.Sprintf(
			"agentloop: dropped label %s while moving this issue to %s — an issue carries exactly one loop/* label. "+
				"Re-add it if you still need it.", l, target))
	}
	if err := r.Tracker.SetLabels(ctx, fresh.Number, withLoopLabel(fresh, target)); err != nil {
		return err
	}
	return r.postNotes(ctx, fresh.Number, notes)
}

// postNotes posts each note as its own comment, in order.
func (r *Runner) postNotes(ctx context.Context, n int, notes []string) error {
	for _, note := range notes {
		if err := r.Tracker.CreateComment(ctx, n, note); err != nil {
			return err
		}
	}
	return nil
}

// clobberedLoopLabels returns the loop/* labels on issue that the move to
// target would erase without anybody noticing: everything except target itself
// and the labels prompt p legitimately moves off (its own input / in-process /
// output / questions / CI-gate labels).
func (r *Runner) clobberedLoopLabels(p *config.Prompt, issue forges.Issue, target string) []string {
	owned := map[string]bool{target: true}
	if p != nil {
		for _, l := range []string{p.InputLabel, p.InProcessLabel, p.OutputLabel, p.QuestionsLabel, p.CIGateLabel} {
			if l != "" {
				owned[l] = true
			}
		}
	}
	var out []string
	for _, l := range loopLabels(issue) {
		if owned[l] {
			continue
		}
		out = append(out, l)
	}
	return out
}

// parkQueuedLabel records an "answer & advance" handoff (issue #775) that a
// loop/* move would otherwise erase: the label itself is dropped by the caller's
// SetLabels, and the intent is persisted so finishOne (or the parked-queue
// sweep) applies it later. It returns the comment the caller posts once its
// label write succeeded ("" when there is nothing to say).
//
// Only one handoff can be parked per issue: first wins. A second, different
// label is reported as ignored rather than overwriting the first, so the
// maintainer learns which of the two is actually queued. Re-parking the label
// that is already queued is a silent no-op so repeated moves do not stack
// duplicate notes.
func (r *Runner) parkQueuedLabel(p *config.Prompt, n int, label string) (string, error) {
	st := r.store(n)
	cur, ok, err := st.Get(queuedNextLabelKey)
	if err != nil {
		return "", err
	}
	if cur = strings.TrimSpace(cur); ok && cur != "" {
		if cur == label {
			return "", nil
		}
		return fmt.Sprintf(
			"agentloop: %s was ignored — %s is already queued for this issue. Re-add %s once the queued handoff has been applied.",
			label, cur, label), nil
	}
	if err := st.Set(queuedNextLabelKey, label); err != nil {
		return "", err
	}
	if err := st.Set(queuedNextLabelAtKey, r.now().UTC().Format(time.RFC3339Nano)); err != nil {
		return "", err
	}
	if r.stats != nil {
		r.stats.queuedTransition++
	}
	return queuedTransitionNote(p, label), nil
}

// queuedTransitionNote renders the comment that explains a parked handoff. One
// wording covers both entry points: resolveMultiLoop parking the label next to
// a running stage, and a loop/* move parking a label that arrived mid-tick.
func queuedTransitionNote(upstream *config.Prompt, queued string) string {
	name, output := "current", "the previous loop/* label"
	if upstream != nil {
		name, output = upstream.Name, upstream.OutputLabel
	}
	return fmt.Sprintf(
		"agentloop: queued transition to %s — the %q stage finishes first (any answers posted on this issue are folded in), "+
			"then the issue moves straight to %s (no need to remove %s by hand).",
		queued, name, queued, output)
}

// applyParkedQueues is the deadlock guard for a parked handoff (issue #1492).
//
// Parking a label is only safe while something is going to apply it. An issue
// sitting on a terminal label (OutputLabel / QuestionsLabel) with a parked queue
// and no run in flight has nothing left to apply it: the answer-folding re-run
// either already happened, or never will because there was no new comment, the
// feedback budget is spent, the cost cap is reached or the issue is rate-limited.
// Queue-first ordering would then leave the issue parked forever — exactly the
// "stopped at loop/plan-done" symptom from #1490, one state earlier.
//
// So after every prompt lane has run (a lane that resumed the session moved the
// issue to its InProcessLabel and finishOne will do the handoff), apply what is
// still parked. Runs once per tick; per-issue failures are joined so one stuck
// issue does not block the rest.
func (r *Runner) applyParkedQueues(ctx context.Context) error {
	seen := map[int]bool{}
	var errs []error
	for _, l := range sortedLabels(r.outputLabelSet()) {
		issues, err := r.Tracker.ListIssuesByLabel(ctx, l, true)
		if err != nil {
			if limited, reset, kind := tracker.IsRateLimitDetail(err); limited {
				r.noteForgeRateLimit("parked-queue", 0, fmt.Sprintf("list %q", l), reset, kind)
				return errors.Join(errs...)
			}
			errs = append(errs, fmt.Errorf("list %q: %w", l, err))
			continue
		}
		for _, issue := range issues {
			if seen[issue.Number] {
				continue
			}
			seen[issue.Number] = true
			if hasAny(issue, r.excluded()) {
				continue
			}
			if err := r.applyParkedQueueOne(ctx, issue); err != nil {
				if limited, reset, kind := tracker.IsRateLimitDetail(err); limited {
					r.noteForgeRateLimit("parked-queue", issue.Number, "apply parked queue", reset, kind)
					return errors.Join(errs...)
				}
				errs = append(errs, fmt.Errorf("issue %d: %w", issue.Number, err))
			}
		}
	}
	return errors.Join(errs...)
}

// applyParkedQueueOne applies the queue parked on one terminal-label issue, or
// does nothing when there is none, a run is still in flight (its finish applies
// the queue), the queue was parked during this very tick, or the queued label
// no longer belongs to a configured prompt.
func (r *Runner) applyParkedQueueOne(ctx context.Context, issue forges.Issue) error {
	n := issue.Number
	// A developer has taken the issue over (#1516 B3): leave it alone until
	// they hand it back.
	if r.devHeld(n) {
		return nil
	}
	st := r.store(n)
	queued, ok, err := st.Get(queuedNextLabelKey)
	if err != nil {
		return err
	}
	queued = strings.TrimSpace(queued)
	if !ok || queued == "" {
		return nil
	}
	// A queue parked this tick (resolveMultiLoop on loop/plan-questions +
	// loop/code) gets one more tick before the sweep may apply it: the answer
	// comment that should be folded in by a re-plan can still be missing from
	// the comment mirror, so this tick's feedback poll may not have dispatched
	// yet. A queue parked before this key existed has no timestamp and is old.
	parkedAt, _, err := st.Get(queuedNextLabelAtKey)
	if err != nil {
		return err
	}
	parkedThisTick, err := r.parkedThisTick(st)
	if err != nil {
		return err
	}
	if parkedThisTick {
		return nil
	}
	// A lock means a run is in flight (or waiting to be finished) for this
	// issue: finishOne owns the handoff, so leave the queue alone. An unreadable
	// lock is treated as "cannot tell" and surfaced: the queue stays parked and
	// the next tick tries again, rather than racing a possibly-live agent.
	_, locked, err := lock.Read(r.lockPath(n))
	if err != nil {
		return fmt.Errorf("read lock: %w", err)
	}
	if locked {
		return nil
	}
	owner := r.promptByInputLabel(queued)
	if owner == nil {
		// The config changed between queuing and now; the key is cleared so the
		// stale queue cannot fire again.
		return clearQueue(st)
	}
	// The key is cleared before the move so the move cannot report the queued
	// label as "already queued", and restored if the move fails, so a forge
	// hiccup leaves the handoff parked for the next tick instead of losing it.
	if err := clearQueue(st); err != nil {
		return err
	}
	if err := r.moveLoopLabel(ctx, r.promptByAnyLabel(loopLabels(issue)), issue, queued); err != nil {
		if rErr := restoreQueue(st, queued, parkedAt); rErr != nil {
			return errors.Join(err, fmt.Errorf("restore queued transition: %w", rErr))
		}
		return err
	}
	if r.stats != nil {
		r.stats.labelRescued++
	}
	return r.Tracker.CreateComment(ctx, n, fmt.Sprintf(
		"agentloop: applied the queued transition to %s — nothing is running on this issue, so there is no run left to hand off from.",
		queued))
}

// parkedThisTick reports whether the queue in st was parked after the current
// tick started.
func (r *Runner) parkedThisTick(st *meta.Store) (bool, error) {
	at, ok, err := st.Get(queuedNextLabelAtKey)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, nil
	}
	t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(at))
	if err != nil {
		return false, fmt.Errorf("parse %s %q: %w", queuedNextLabelAtKey, at, err)
	}
	return !t.Before(r.tickStart), nil
}

// restoreQueue puts back a handoff cleared by clearQueue, with its timestamp
// when it had one.
func restoreQueue(st *meta.Store, queued, parkedAt string) error {
	if err := st.Set(queuedNextLabelKey, queued); err != nil {
		return err
	}
	if parkedAt == "" {
		return nil
	}
	return st.Set(queuedNextLabelAtKey, parkedAt)
}

// clearQueue removes a parked handoff and its timestamp.
func clearQueue(st *meta.Store) error {
	if err := st.Delete(queuedNextLabelKey); err != nil {
		return err
	}
	return st.Delete(queuedNextLabelAtKey)
}

// promptByAnyLabel returns the prompt that owns any of the given loop/* labels,
// or nil when none does. applyParkedQueueOne uses it to tell moveLoopLabel which
// prompt's labels are the ones being moved off.
func (r *Runner) promptByAnyLabel(labels []string) *config.Prompt {
	for _, l := range labels {
		for _, p := range r.Repo.Prompts {
			switch l {
			case p.InputLabel, p.InProcessLabel, p.OutputLabel, p.QuestionsLabel, p.CIGateLabel:
				return p
			}
		}
	}
	return nil
}

// sortedLabels returns the set's keys in a stable order so a sweep visits
// labels deterministically.
func sortedLabels(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for l := range set {
		out = append(out, l)
	}
	sort.Strings(out)
	return out
}
