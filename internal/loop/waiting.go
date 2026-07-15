package loop

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"

	forges "github.com/git-pkgs/forge"
)

// waitingMarker delimits the agentloop-managed section that lists the
// dependencies an issue is currently waiting on. The marker is shared
// across all prompts of a loop (unlike planSectionMarker, which is keyed
// per prompt) because waiting state is a property of the issue, not of
// any specific prompt.
const waitingMarker = "agentloop:waiting"

// renderWaitingSection returns the markdown body for the
// "<!-- agentloop:waiting -->" block listing the unmet dependencies, or
// "" when unmet is empty (in which case the caller strips the block
// rather than writing it).
func renderWaitingSection(unmet []UnmetDep) string {
	if len(unmet) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("## agentloop\n\n")
	sb.WriteString("⏳ Waiting before starting work — this issue declares dependencies that are not yet closed:\n\n")
	for _, d := range unmet {
		fmt.Fprintf(&sb, "- #%d (%s)\n", d.Number, d.Reason)
	}
	sb.WriteString("\nagentloop will start automatically once all dependencies are closed.")
	return sb.String()
}

// applyWaitingSection returns the new issue body for the given waiting
// state. When unmet is empty the agentloop:waiting block is removed (if
// present); otherwise the block is upserted at the bottom of body via
// appendManagedSection.
func applyWaitingSection(body string, unmet []UnmetDep) string {
	if len(unmet) == 0 {
		return stripManagedSection(body, waitingMarker)
	}
	return appendManagedSection(body, waitingMarker, renderWaitingSection(unmet))
}

// parseWaitingSectionDeps extracts the ascending, deduplicated list of issue
// numbers listed in the agentloop:waiting block of body. Returns nil when the
// block is absent or empty — renderWaitStateNote uses the resulting slice to
// decide whether to specialise its chip into "waiting for depends-on issue".
//
// The block content is written by renderWaitingSection as one "- #N (reason)"
// line per unmet dependency; we only need the issue numbers here so the note
// at the top of the issue can name (and, on GitHub, auto-link to) the same
// issues the waiting block already lists in full.
func parseWaitingSectionDeps(body string) []int {
	inner := extractManagedSection(body, waitingMarker)
	if inner == "" {
		return nil
	}
	seen := map[int]bool{}
	for _, m := range issueRef.FindAllStringSubmatch(inner, -1) {
		n, err := strconv.Atoi(m[1])
		if err != nil || n <= 0 {
			continue
		}
		seen[n] = true
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]int, 0, len(seen))
	for n := range seen {
		out = append(out, n)
	}
	sort.Ints(out)
	return out
}

// syncWaitingSection upserts (or removes) the agentloop:waiting block on
// issue so the body reflects the current unmet-dependency set. It is the
// single point that calls UpdateIssueBody for the dependency flow, and
// it never writes when nothing changes:
//
//   - The common no-deps case (unmet empty AND no existing block on the
//     already-loaded issue.Body) short-circuits without re-fetching.
//   - Otherwise the issue is re-fetched so a concurrent body edit since
//     the tick started is not clobbered, and the write is skipped when
//     the desired body is byte-identical to the current one.
//
// A non-nil error from the tracker is returned so the caller can collect
// it alongside the other per-issue errors; the waiting/start decision
// itself is taken by the caller from unmet, not from this function.
func (r *Runner) syncWaitingSection(ctx context.Context, issue forges.Issue, unmet []UnmetDep) error {
	if len(unmet) == 0 && !strings.Contains(issue.Body, "<!-- "+waitingMarker+" -->") {
		return nil
	}
	fresh, err := r.Tracker.GetIssue(ctx, issue.Number)
	if err != nil {
		return fmt.Errorf("get issue for waiting section: %w", err)
	}
	newBody := applyWaitingSection(fresh.Body, unmet)
	if newBody == fresh.Body {
		return nil
	}
	return r.Tracker.UpdateIssueBody(ctx, issue.Number, newBody)
}
