package loop

import (
	"context"
	"errors"
	"fmt"
	"sort"

	"github.com/guettli/agentloop/internal/tracker"
)

// syncWaitStateForOpenIssues walks every open issue and re-derives its
// top-of-body "Current state:" line from the timeline once per tick (#591).
// Since #900 the same call also upserts the agentloop:ui-link block on the
// same body — syncTimelineSection handles both in one pass so a reader of
// the forge issue always sees the "Open in AgentLoop UI" jump link even for
// an issue that never transitions.
//
// This is what replaces the old acknowledgeOpenedIssues / agentloop:seen
// split. That fast-path only ran for issues the webhook layer reported as
// freshly opened, and the richer agentloop:waitstate block was only written
// on daemon-driven state transitions — so an issue that arrived already
// classified (loop/* set by a human, a redelivered webhook, an external
// mirror) kept a stale or missing "Current state:" line. Sweeping every open
// issue per tick makes the line self-healing: it always exists, always sits
// at the top, and is always re-derived from the current labels + timeline.
// The UI-link block is now self-healing for the same reason: an issue that
// opens and never transitions (or opens between a tick and its first
// transition) used to be served without the "Open in AgentLoop UI" link
// because only refreshAndSummarize wrote it (#900).
//
// It mirrors reconcileReverseDeps: syncTimelineSection re-fetches the issue,
// rebuilds the timeline and writes the body only when it actually changes, so
// steady-state ticks make no UpdateIssueBody calls. Per-issue failures are
// collected and joined so one stuck issue does not block the rest, and a
// rate-limit verdict stops the sweep early — same shape as the other passes.
//
// Freshly-opened issues (the OpenedIssues hint set) are visited first so the
// "received, queued" acknowledgement lands as fast as the old seen block did.
func (r *Runner) syncWaitStateForOpenIssues(ctx context.Context) error {
	issues, err := r.Tracker.ListIssues(ctx, true)
	if err != nil {
		return fmt.Errorf("list issues: %w", err)
	}
	if len(issues) == 0 {
		return nil
	}
	// Process the freshly-opened issues before the rest. Stable so each group
	// keeps its numeric order; a nil OpenedIssues map reads as all-false, which
	// leaves the plain numeric order ListIssues already returned.
	sort.SliceStable(issues, func(i, j int) bool {
		return r.OpenedIssues[issues[i].Number] && !r.OpenedIssues[issues[j].Number]
	})
	var errs []error
	for i := range issues {
		issue := issues[i]
		if err := r.syncTimelineSection(ctx, &issue); err != nil {
			if limited, reset, kind := tracker.IsRateLimitDetail(err); limited {
				r.noteForgeRateLimit("preflight", issue.Number, "sync waitstate", reset, kind)
				return errors.Join(errs...)
			}
			errs = append(errs, fmt.Errorf("issue %d: sync waitstate: %w", issue.Number, err))
		}
	}
	return errors.Join(errs...)
}
