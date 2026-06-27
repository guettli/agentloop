package loop

import (
	"context"
	"fmt"

	forges "github.com/git-pkgs/forge"
)

// issueLinkMarker delimits the agentloop-managed section at the top of a code
// PR's body that links back to the originating issue. The marker is shared
// across loops/prompts because the link is a property of the PR-to-issue
// relation, not of any specific prompt — like waitingMarker for issue bodies.
const issueLinkMarker = "agentloop:issue-link"

// renderIssueLinkSection returns the markdown for the issue-link block: a
// short "Closes #N — Title" line so the PR's relationship to its issue is
// visible at a glance, and so forges that honour the "Closes #N" linkage
// auto-close the issue when the PR merges.
func renderIssueLinkSection(issue forges.Issue) string {
	if issue.Title == "" {
		return fmt.Sprintf("Closes #%d", issue.Number)
	}
	return fmt.Sprintf("Closes #%d — %s", issue.Number, issue.Title)
}

// syncCodePRIssueLink upserts two managed blocks at the top of the code PR's
// body so the link to the originating issue and the deep-link into the
// AgentLoop web UI are always visible. Reconciliation is a byte-equality
// check on the rewritten body: the forge is updated only when one of the
// managed sections has drifted (the agent's initial body had no links, the
// issue title changed, a marker was deleted, ...).
//
// The agentloop:ui-link block is force-anchored to the very top of the
// description via forceTopManagedSection so it stays at the top of the PR
// even after another managed block has been prepended above an
// already-installed UI link block (issue #538); the agentloop:issue-link
// block follows below it.
//
// Idempotent: a second tick on a body that already carries the up-to-date
// blocks leaves the PR untouched. Plan PRs are excluded — their body is
// already managed by publishPlanPR and contains the issue reference.
func (r *Runner) syncCodePRIssueLink(ctx context.Context, issue forges.Issue, prNumber int) error {
	if prNumber <= 0 {
		return nil
	}
	body, err := r.Tracker.GetPRBody(ctx, prNumber)
	if err != nil {
		return fmt.Errorf("get PR #%d body: %w", prNumber, err)
	}
	newBody := prependManagedSection(body, issueLinkMarker, renderIssueLinkSection(issue))
	newBody = forceTopManagedSection(newBody, uiLinkMarker, renderUILinkSection(r.Loop.Name, issue.Number))
	if newBody == body {
		return nil
	}
	return r.Tracker.UpdatePRBody(ctx, prNumber, newBody)
}
