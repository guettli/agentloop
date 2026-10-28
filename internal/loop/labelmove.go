package loop

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"strings"

	forges "github.com/git-pkgs/forge"

	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/tracker"
)

// moveLoopLabel writes the state machine's "move": the issue ends up carrying
// exactly the single loop/* label target, with every non-loop label preserved.
//
// Unlike a bare withLoopLabel + SetLabels it computes the written set from a
// FRESH read of the issue rather than from the snapshot the tick listed earlier.
// SetLabels is a full replace, so a label a human added after that snapshot was
// taken — the "post your answers, then add loop/code" flow — used to be erased
// by the very next transition, silently (issue #1492, seen on #1490: loop/code
// and automerge were both wiped one second after they were set).
//
// Any loop/* label the move would drop that is a DIFFERENT prompt's InputLabel
// is parked as an "answer & advance" handoff instead (see parkQueuedLabel), so
// the intent survives the move and fires when the run finishes. A dropped
// loop/* label that cannot be queued is named in a comment: a silent drop
// leaves the issue looking finished when it is not.
func (r *Runner) moveLoopLabel(ctx context.Context, p *config.Prompt, issue forges.Issue, target string) error {
	return r.moveLoopLabelFrom(ctx, p, r.freshIssue(ctx, issue), target)
}

// moveLoopLabelFrom is moveLoopLabel for a caller that already holds a fresh
// read of the issue (finishOne settles its final target against one before the
// transition bookkeeping runs, so re-reading here would cost a second GET).
func (r *Runner) moveLoopLabelFrom(ctx context.Context, p *config.Prompt, fresh forges.Issue, target string) error {
	if err := r.rescueLoopLabels(ctx, p, fresh, target); err != nil {
		return err
	}
	return r.Tracker.SetLabels(ctx, fresh.Number, withLoopLabel(fresh, target))
}

// freshIssue re-reads the issue from the live forge. On any error it falls back
// to the caller's snapshot and says so: a forge hiccup must not block a
// transition the agent already earned, it only costs the race protection the
// fresh read buys.
func (r *Runner) freshIssue(ctx context.Context, issue forges.Issue) forges.Issue {
	fresh, err := r.Tracker.GetIssueLive(ctx, issue.Number)
	if err != nil {
		slog.ErrorContext(ctx, "live issue read before label move failed; using the tick's snapshot",
			"component", "loop", "issue", issue.Number, "err", err)
		if r.stats != nil {
			r.stats.staleLabelMove++
		}
		return issue
	}
	return fresh
}

// rescueLoopLabels inspects the loop/* labels a move to target would drop and
// gives each one a home: another prompt's InputLabel is parked as a queued
// handoff, anything else is named in a comment. The labels p itself owns are
// the state being legitimately moved off, so they are never reported.
func (r *Runner) rescueLoopLabels(ctx context.Context, p *config.Prompt, fresh forges.Issue, target string) error {
	own := promptLoopLabels(p)
	for _, l := range loopLabels(fresh) {
		if l == target || own[l] {
			continue
		}
		if next := r.promptByInputLabel(l); next != nil && next.Name != p.Name {
			parked, err := r.parkQueuedLabel(ctx, fresh, p, l)
			if err != nil {
				return err
			}
			if parked && r.stats != nil {
				r.stats.labelRescued++
			}
			continue
		}
		// Not a queueable handoff (a foreign in-process / terminal / CI-gate
		// label, or a loop/* label of a prompt that no longer exists). The move
		// still proceeds — the next tick's resolveMultiLoop sorts out whatever
		// shape remains — but the drop is on the record.
		if r.stats != nil {
			r.stats.labelDropNoted++
		}
		note := fmt.Sprintf(
			"agentloop: dropped label %s while moving this issue to %s — an issue carries at most one "+
				"loop/* label, and %s is not the input label of another prompt so it could not be queued. "+
				"Re-add it if it was meant to be the next step.",
			l, target, l)
		if err := r.Tracker.CreateComment(ctx, fresh.Number, note); err != nil {
			return err
		}
	}
	return nil
}

// noteDroppedLoopLabels names every loop/* label a TERMINAL move drops. Unlike
// rescueLoopLabels it never parks a handoff: cleanup clears the queue key right
// after a terminal write, so a queue recorded here would be discarded moments
// later — and with the run over there is nothing left to consume one anyway.
// terminalTarget has already taken the first competing InputLabel as the move's
// target, so whatever reaches here is a label that lost the race. Say so.
func (r *Runner) noteDroppedLoopLabels(ctx context.Context, p *config.Prompt, fresh forges.Issue, target string) error {
	own := promptLoopLabels(p)
	for _, l := range loopLabels(fresh) {
		if l == target || own[l] {
			continue
		}
		if r.stats != nil {
			r.stats.labelDropNoted++
		}
		note := fmt.Sprintf(
			"agentloop: dropped label %s while moving this issue to %s — an issue carries at most one "+
				"loop/* label, and this transition is the end of the run, so %s could not be queued behind "+
				"it. Re-add it once the issue reaches a state you want to advance from.",
			l, target, l)
		if err := r.Tracker.CreateComment(ctx, fresh.Number, note); err != nil {
			return err
		}
	}
	return nil
}

// terminalTarget settles the loop/* label a finished run lands on. A handoff
// parked while the run was going wins over the prompt's own terminal label
// (issue #775); so does a different prompt's InputLabel the issue is carrying
// right now, which is the same intent arriving too late for anything to have
// parked it — after resolveMultiLoop had already swept this tick (issue #1492).
// Either way there is no run left to wait for, so the label is applied directly
// rather than parked.
func (r *Runner) terminalTarget(ctx context.Context, p *config.Prompt, fresh forges.Issue, target string) string {
	if queued := r.applyQueuedTransition(ctx, p, fresh); queued != "" {
		return queued
	}
	late := r.lateQueuedInput(fresh, p)
	if late == "" {
		return target
	}
	r.noteAppliedTransition(ctx, fresh.Number, appliedTransitionNote(p, late))
	if r.stats != nil {
		r.stats.labelRescued++
	}
	return late
}

// parkQueuedLabel persists queued as the issue's "answer & advance" handoff
// (issue #775) and posts the note explaining the deferred transition. Reports
// whether the queue was recorded.
//
// First wins: only one handoff can be parked per issue, so a second competing
// InputLabel is reported as ignored rather than overwriting the first. Without
// that, two labels added in quick succession would resolve to whichever write
// landed last, which is not something the user can reason about.
func (r *Runner) parkQueuedLabel(ctx context.Context, issue forges.Issue, upstream *config.Prompt, queued string) (bool, error) {
	st := r.store(issue.Number)
	cur, ok, err := st.Get(queuedNextLabelKey)
	if err != nil {
		return false, err
	}
	if cur = strings.TrimSpace(cur); ok && cur != "" {
		if cur == queued {
			return false, nil // already parked; nothing new to say
		}
		note := fmt.Sprintf(
			"agentloop: %s was ignored — %s is already queued for this issue. Only one handoff can be "+
				"queued at a time; re-add %s once the issue reaches %s.",
			queued, cur, queued, cur)
		return false, r.Tracker.CreateComment(ctx, issue.Number, note)
	}
	if err := st.Set(queuedNextLabelKey, queued); err != nil {
		return false, err
	}
	if r.stats != nil {
		r.stats.queuedTransition++
	}
	return true, r.Tracker.CreateComment(ctx, issue.Number, queuedTransitionNote(upstream, queued))
}

// queuedTransitionNote is the comment posted when a handoff is parked.
func queuedTransitionNote(upstream *config.Prompt, queued string) string {
	return fmt.Sprintf(
		"agentloop: queued transition to %s — the current %q run will finish first, then the issue "+
			"moves straight to %s (no need to remove %s by hand).",
		queued, upstream.Name, queued, upstream.OutputLabel)
}

// noteAppliedTransition records an honoured handoff. Best-effort: the label
// move is what matters, so a dropped note is not worth aborting it for.
func (r *Runner) noteAppliedTransition(ctx context.Context, n int, note string) {
	if err := r.Tracker.CreateComment(ctx, n, note); err != nil {
		slog.ErrorContext(ctx, "post queued transition note failed", "component", "loop", "issue", n, "err", err)
	}
}

// appliedTransitionNote is the comment posted when a finished run hands off to
// its queued label instead of its own terminal state.
func appliedTransitionNote(upstream *config.Prompt, queued string) string {
	return fmt.Sprintf(
		"agentloop: applying the queued transition to %s now that the %q run has finished.",
		queued, upstream.Name)
}

// promptLoopLabels is the set of loop/* labels a prompt owns: the states it
// moves an issue between. A move by that prompt is allowed to clear them.
func promptLoopLabels(p *config.Prompt) map[string]bool {
	set := map[string]bool{}
	for _, l := range []string{p.InputLabel, p.InProcessLabel, p.OutputLabel, p.QuestionsLabel, p.CIGateLabel} {
		if l != "" {
			set[l] = true
		}
	}
	return set
}

// promptByTerminalLabel returns the prompt whose OutputLabel or QuestionsLabel
// is label, or nil when none matches. Both are terminal states for their prompt
// — "ready for the next stage" and "waiting for reviewer answers".
func (r *Runner) promptByTerminalLabel(label string) *config.Prompt {
	for _, p := range r.Repo.Prompts {
		if p.OutputLabel == label || (p.QuestionsLabel != "" && p.QuestionsLabel == label) {
			return p
		}
	}
	return nil
}

// lateQueuedInput returns a different prompt's InputLabel the issue carries
// right now, or "" when it carries none. finishOne uses it to catch the label
// that landed while the run was going — after resolveMultiLoop had already
// swept this tick, so nothing parked it in meta. There is no run left to wait
// for at that point, so the label becomes the transition target directly.
func (r *Runner) lateQueuedInput(issue forges.Issue, p *config.Prompt) string {
	own := promptLoopLabels(p)
	for _, l := range loopLabels(issue) {
		if own[l] {
			continue
		}
		if next := r.promptByInputLabel(l); next != nil && next.Name != p.Name {
			return l
		}
	}
	return ""
}

// sweepQueuedTransitions applies a parked "answer & advance" handoff that
// nothing is going to consume. Queueing the handoff (rather than letting it
// win immediately) is only safe with this backstop: an issue parked on a
// terminal label with a queued InputLabel and no run in flight has nobody left
// to fire the transition — the answer comment was already forwarded, or the
// feedback budget / cost cap / rate limit means no resume will ever happen —
// and would otherwise sit there forever (issue #1492).
//
// Runs after every prompt's finish/start/poll pass so a handoff parked earlier
// in this same tick still gets its answer-folding re-plan: that run holds a
// live lock by the time the sweep looks.
func (r *Runner) sweepQueuedTransitions(ctx context.Context) error {
	entries, err := os.ReadDir(r.IssuesDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		n, ok := metaDirNumber(e.Name())
		if !ok {
			continue
		}
		if err := r.sweepQueuedTransitionOne(ctx, n); err != nil {
			if limited, reset, kind := tracker.IsRateLimitDetail(err); limited {
				r.noteForgeRateLimit("queued-transition", n, "sweep queued transitions", reset, kind)
				return nil
			}
			errs = append(errs, fmt.Errorf("issue %d: %w", n, err))
		}
	}
	return errors.Join(errs...)
}

// sweepQueuedTransitionOne is the per-issue body of sweepQueuedTransitions,
// split out so tests can drive it directly.
func (r *Runner) sweepQueuedTransitionOne(ctx context.Context, n int) error {
	st := r.store(n)
	queued, ok, err := st.Get(queuedNextLabelKey)
	if err != nil {
		return err
	}
	if queued = strings.TrimSpace(queued); !ok || queued == "" {
		return nil
	}
	// A live run consumes the queue itself when it finishes (finishOne).
	if _, live, err := r.isHeldLive(r.lockPath(n)); err != nil {
		return err
	} else if live {
		return nil
	}
	issue, err := r.Tracker.GetIssueLive(ctx, n)
	if err != nil {
		if errors.Is(err, forges.ErrNotFound) {
			return nil
		}
		return err
	}
	// A closed or escalated issue must not be advanced behind the human's
	// back; resolveMultiLoop owns anything still carrying an ambiguous label
	// set, and an issue on an input / in-process label is already moving.
	if issue.State != "open" || hasLabel(issue, SupervisorLabel) {
		return nil
	}
	cur := loopLabels(issue)
	if len(cur) != 1 {
		return nil
	}
	upstream := r.promptByTerminalLabel(cur[0])
	if upstream == nil {
		return nil
	}
	if queued == cur[0] || r.promptByInputLabel(queued) == nil {
		// The queued label no longer names another prompt's input state (the
		// config changed since it was parked): drop it rather than fire it.
		return st.Delete(queuedNextLabelKey)
	}
	if err := st.Delete(queuedNextLabelKey); err != nil {
		return err
	}
	r.noteAppliedTransition(ctx, n, fmt.Sprintf(
		"agentloop: applying the queued transition to %s — the %q prompt has nothing left to run on this issue, "+
			"so there is no run left to wait for.",
		queued, upstream.Name))
	if r.stats != nil {
		r.stats.labelRescued++
	}
	return r.moveLoopLabelFrom(ctx, upstream, issue, queued)
}
