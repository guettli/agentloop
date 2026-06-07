package loop

import (
	"context"
	"errors"
	"regexp"
	"sort"
	"strconv"

	forges "github.com/git-pkgs/forge"
)

// dependsOnLine matches a line that declares one or more issue dependencies.
// The keyword is "Depends on" (case-insensitive), optionally followed by a
// colon. The captured group holds the rest of the line, which is then scanned
// for "#N" tokens. Anchoring to line start (with the multiline flag) keeps
// casual prose like "this depends on what we discussed in #123" from being
// picked up — only declarative lines count.
var dependsOnLine = regexp.MustCompile(`(?im)^\s*depends on:?\s+(.+?)\s*$`)

// issueRef extracts "#N" tokens from a single declaration line's tail.
var issueRef = regexp.MustCompile(`#(\d+)`)

// parseDependencies returns the issue numbers referenced by every "Depends on"
// declaration in body. The result is sorted ascending and deduped; the issue's
// own number is filtered out so a self-reference cannot deadlock the loop.
func parseDependencies(body string, self int) []int {
	seen := map[int]bool{}
	for _, m := range dependsOnLine.FindAllStringSubmatch(body, -1) {
		for _, ref := range issueRef.FindAllStringSubmatch(m[1], -1) {
			n, err := strconv.Atoi(ref[1])
			if err != nil || n <= 0 || n == self {
				continue
			}
			seen[n] = true
		}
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

// unmetDependencies returns the dependency numbers that are not yet closed
// (still open, or unreachable via GetIssue). A non-empty result means the
// issue must keep waiting. An error from the tracker that is not ErrNotFound
// is propagated so the caller can decide (the loop collects errors and keeps
// processing other issues).
//
// A reference that resolves to ErrNotFound is treated as unmet — the user
// likely typo'd the number, and silently ignoring such refs would let issue B
// run when it shouldn't.
func (r *Runner) unmetDependencies(ctx context.Context, issue forges.Issue) ([]int, error) {
	deps := parseDependencies(issue.Body, issue.Number)
	if len(deps) == 0 {
		return nil, nil
	}
	var unmet []int
	for _, n := range deps {
		dep, err := r.Tracker.GetIssue(ctx, n)
		if errors.Is(err, forges.ErrNotFound) {
			unmet = append(unmet, n)
			continue
		}
		if err != nil {
			return nil, err
		}
		if dep.State != "closed" {
			unmet = append(unmet, n)
		}
	}
	return unmet, nil
}
