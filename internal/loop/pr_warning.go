package loop

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/guettli/agentloop/internal/tracker"
)

// prLoopWarningMarker delimits the managed warning block placed at the top of
// a pull request when a user applies a loop/* label to it (issue #1129).
const prLoopWarningMarker = "agentloop:pr-warning"

const prLoopWarningContent = `⚠️ **AgentLoop only works on issues, not on pull requests.**

Remove ` + "`loop/…`" + ` labels from this pull request and apply them to the corresponding issue instead.`

// renderPRLoopWarning returns the body for the pr-warning managed block.
func renderPRLoopWarning() string {
	return prLoopWarningContent
}

// hasLoopLabelPR reports whether any label in names starts with the loop/ namespace.
func hasLoopLabelPR(labels []string) bool {
	for _, l := range labels {
		if isLoopLabel(l) {
			return true
		}
	}
	return false
}

// reconcilePRLoopWarnings scans open PRs and ensures that PRs carrying loop/* labels
// have the warning block at the top of their description, and that PRs without loop/*
// labels have the warning block removed (issue #1129).
func (r *Runner) reconcilePRLoopWarnings(ctx context.Context) error {
	prs, err := r.Tracker.ListOpenPRs(ctx)
	if err != nil {
		return fmt.Errorf("list open PRs: %w", err)
	}
	var errs []error
	for _, pr := range prs {
		if err := r.syncPRLoopWarning(ctx, pr); err != nil {
			errs = append(errs, fmt.Errorf("PR #%d: %w", pr.Number, err))
		}
	}
	return errors.Join(errs...)
}

func (r *Runner) syncPRLoopWarning(ctx context.Context, pr tracker.PR) error {
	body, err := r.Tracker.GetPRBody(ctx, pr.Number)
	if err != nil {
		return fmt.Errorf("get PR body: %w", err)
	}
	var newBody string
	if hasLoopLabelPR(pr.Labels) {
		newBody = forceTopManagedSection(body, prLoopWarningMarker, renderPRLoopWarning())
	} else {
		if !strings.Contains(body, prLoopWarningMarker) {
			return nil
		}
		newBody = stripManagedSection(body, prLoopWarningMarker)
	}
	if newBody == body {
		return nil
	}
	return r.Tracker.UpdatePRBody(ctx, pr.Number, newBody)
}
