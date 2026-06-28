package loop

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/guettli/agentloop/internal/tracker"
)

// seenMarker delimits the agentloop-managed section that pins a one-line
// "AgentLoop received this issue" acknowledgement to the TOP of an issue
// body (#539). The note appears as soon as the issues/opened webhook is
// verified — well before the tick has classified the issue into a wait
// state — so the reporter sees confirmation that the daemon is on the case
// instead of an untouched body.
//
// The block is superseded by the richer agentloop:waitstate block once the
// tick produces a wait classification: applySeenSection refuses to overwrite
// a body that already carries the wait-state block, and applyWaitStateNote
// strips this marker in the same UpdateIssueBody write so a reader never
// sees both notes at once.
const seenMarker = "agentloop:seen"

// renderSeenSection returns the markdown body for the
// "<!-- agentloop:seen -->" block. The wording mirrors the "Current state:"
// prefix that the wait-state block uses (#537), so a reader sees the same
// label whether the tick has classified the wait or not.
func renderSeenSection() string {
	return "**Current state:** 👀 AgentLoop received this issue and queued it for processing."
}

// applySeenSection upserts the agentloop:seen block at the TOP of body via
// prependManagedSection. Returns body unchanged when body already carries
// an agentloop:waitstate block: the richer wait-state note is the better
// acknowledgement, so a tick that has already classified the issue must not
// be regressed back to the bare "received" wording.
func applySeenSection(body string) string {
	if strings.Contains(body, "<!-- "+waitStateMarker+" -->") {
		return body
	}
	return prependManagedSection(body, seenMarker, renderSeenSection())
}

// syncSeenSection upserts the agentloop:seen block on issue number so the
// body reflects the "received" acknowledgement (#539). Mirrors the other
// per-issue body-syncing helpers: the issue is re-fetched so a concurrent
// body edit since the webhook arrived is not clobbered, and the write is
// skipped when the desired body is byte-identical to the current one.
//
// Returns nil (without an UpdateIssueBody call) when the issue body already
// carries an agentloop:waitstate block — see applySeenSection for the
// reasoning.
func (r *Runner) syncSeenSection(ctx context.Context, number int) error {
	fresh, err := r.Tracker.GetIssue(ctx, number)
	if err != nil {
		return fmt.Errorf("get issue for seen section: %w", err)
	}
	newBody := applySeenSection(fresh.Body)
	if newBody == fresh.Body {
		return nil
	}
	return r.Tracker.UpdateIssueBody(ctx, number, newBody)
}

// acknowledgeOpenedIssues writes the agentloop:seen block on every issue
// that arrived via an issues/opened webhook since the previous tick (#539).
// It runs at the very start of Run(), before any prompt-level processing,
// so the reporter sees confirmation that AgentLoop received the issue even
// when the rest of the tick is delayed or the issue is later skipped (e.g.
// no input label, dependency wait).
//
// Failures are collected as per-issue errors and joined so one stuck issue
// does not block the acknowledgement of the others.
func (r *Runner) acknowledgeOpenedIssues(ctx context.Context) error {
	if len(r.OpenedIssues) == 0 {
		return nil
	}
	var errs []error
	for n := range r.OpenedIssues {
		if n <= 0 {
			continue
		}
		if err := r.syncSeenSection(ctx, n); err != nil {
			if limited, reset, kind := tracker.IsRateLimitDetail(err); limited {
				r.noteForgeRateLimit("preflight", n, "ack opened", reset, kind)
				return nil
			}
			errs = append(errs, fmt.Errorf("issue %d: ack opened: %w", n, err))
		}
	}
	return errors.Join(errs...)
}
