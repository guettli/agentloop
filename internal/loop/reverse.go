package loop

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	forges "github.com/git-pkgs/forge"
)

// reverseDepsMarker delimits the agentloop-managed section on an issue A that
// lists every other open issue B which declares "Depends on #A". It is
// reconciled every tick by reconcileReverseDeps so an issue that gains or
// loses a reverse-dependency has its block kept in sync without any manual
// editing.
const reverseDepsMarker = "agentloop:reverse-deps"

// ReverseDep names one open issue B whose body declares a dependency on
// issue A. Number is B's issue number; Title and HTMLURL are recorded so the
// rendered block in A can show a human-readable label and link back to B.
type ReverseDep struct {
	Number  int
	Title   string
	HTMLURL string
}

// renderReverseDepsSection returns the markdown body for the
// "<!-- agentloop:reverse-deps -->" block listing the issues that depend on
// the current one. Returns "" when deps is empty so the caller strips the
// block rather than writing an empty section.
func renderReverseDepsSection(deps []ReverseDep) string {
	if len(deps) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("## agentloop: reverse-dependencies\n\n")
	sb.WriteString("The following open issues declare a dependency on this one:\n\n")
	for _, d := range deps {
		if d.Title != "" {
			fmt.Fprintf(&sb, "- #%d — %s\n", d.Number, d.Title)
			continue
		}
		fmt.Fprintf(&sb, "- #%d\n", d.Number)
	}
	return sb.String()
}

// applyReverseDepsSection returns the new issue body for the given
// reverse-dependency set. When deps is empty the agentloop:reverse-deps block
// is stripped (if present); otherwise it is upserted at the bottom of body
// via appendManagedSection (the same helper the waiting section uses).
func applyReverseDepsSection(body string, deps []ReverseDep) string {
	if len(deps) == 0 {
		return stripManagedSection(body, reverseDepsMarker)
	}
	return appendManagedSection(body, reverseDepsMarker, renderReverseDepsSection(deps))
}

// reconcileReverseDeps walks every open issue in the repository, parses each
// one's "Depends on #N" lines, inverts the relation into a reverse-dependency
// map, and upserts (or strips) the agentloop:reverse-deps block on every open
// issue accordingly. The walk is repository-wide because a depender can name
// any open issue, not only ones the loop manages — and because cleanup also
// requires visiting every issue, so a stale block on A is removed the tick
// the last B that referenced A drops its "Depends on #A" line.
//
// Dependent issues by non-allowlisted authors are ignored (#1596).
//
// Per-issue write errors are collected and returned joined so one stuck
// issue does not block reconciliation of the rest of the repository.
func (r *Runner) reconcileReverseDeps(ctx context.Context) error {
	issues, err := r.Tracker.ListIssues(ctx, true)
	if err != nil {
		return fmt.Errorf("list issues: %w", err)
	}
	if len(issues) == 0 {
		return nil
	}
	// Index by issue number so we can look up titles/URLs for the depending
	// issues when rendering the block on the depended-on issue.
	byNum := make(map[int]forges.Issue, len(issues))
	for _, is := range issues {
		byNum[is.Number] = is
	}
	// Invert "B depends on A" into "A is depended on by [Bs]". Self-references
	// are filtered out by parseDependencies.
	reverse := map[int][]ReverseDep{}
	for _, b := range issues {
		// Only allowlisted authors' issues count as dependents (#1596): B's
		// title is copied into A's body and from there into A's agent prompt,
		// so a stranger's issue must not be able to place text there. Since
		// every block is recomputed from scratch, an existing block that
		// still lists a stranger's issue is rewritten without it.
		if !r.loginAllowed(b.Author.Login) {
			continue
		}
		for _, aNum := range parseDependencies(b.Body, b.Number) {
			// Only attach back-links to open issues we can see. A reference
			// to an unknown / closed issue surfaces in B's own waiting block
			// (as "(not found)" / "(open)") instead.
			if _, ok := byNum[aNum]; !ok {
				continue
			}
			reverse[aNum] = append(reverse[aNum], ReverseDep{
				Number:  b.Number,
				Title:   b.Title,
				HTMLURL: b.HTMLURL,
			})
		}
	}
	// Apply / strip the block on every open issue. Iterating all of them (not
	// just the ones in `reverse`) is what makes the reconciler self-healing:
	// when B stops depending on A, A drops out of `reverse` and we still
	// visit A to strip the now-stale block.
	var errs []error
	for _, a := range issues {
		deps := reverse[a.Number]
		sort.Slice(deps, func(i, j int) bool { return deps[i].Number < deps[j].Number })
		if err := r.syncReverseDepsSection(ctx, a, deps); err != nil {
			errs = append(errs, fmt.Errorf("issue %d: %w", a.Number, err))
		}
	}
	return errors.Join(errs...)
}

// syncReverseDepsSection upserts (or removes) the agentloop:reverse-deps
// block on issue so the body reflects the current set of issues depending
// on it. It mirrors syncWaitingSection: the no-deps + no-existing-block case
// short-circuits without a re-fetch, otherwise the issue is re-fetched so a
// concurrent body edit during the tick is not clobbered, and the write is
// skipped when the desired body is byte-identical to the current one.
func (r *Runner) syncReverseDepsSection(ctx context.Context, issue forges.Issue, deps []ReverseDep) error {
	if len(deps) == 0 && !strings.Contains(issue.Body, "<!-- "+reverseDepsMarker+" -->") {
		return nil
	}
	fresh, err := r.Tracker.GetIssue(ctx, issue.Number)
	if err != nil {
		return fmt.Errorf("get issue for reverse-deps section: %w", err)
	}
	newBody := applyReverseDepsSection(fresh.Body, deps)
	if newBody == fresh.Body {
		return nil
	}
	return r.Tracker.UpdateIssueBody(ctx, issue.Number, newBody)
}
