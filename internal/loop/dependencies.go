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

// Dependency reasons reported by unmetDependencies. They show up verbatim
// in the rendered agentloop:waiting section ("#N (open)", "#N (not found)")
// so the user can tell the difference between a dependency that simply has
// not been closed yet and a likely typo'd issue number.
const (
	depReasonOpen     = "open"
	depReasonNotFound = "not found"
)

// UnmetDep describes a single dependency that is blocking an issue from
// starting. Reason is one of depReasonOpen / depReasonNotFound.
type UnmetDep struct {
	Number int
	Reason string
}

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

// unmetDependencies returns the dependencies that are not yet closed (still
// open, or unreachable via GetIssue). A non-empty result means the issue must
// keep waiting. An error from the tracker that is not ErrNotFound is
// propagated so the caller can decide (the loop collects errors and keeps
// processing other issues).
//
// A reference that resolves to ErrNotFound is treated as unmet — the user
// likely typo'd the number, and silently ignoring such refs would let issue B
// run when it shouldn't. The "not found" case is reported via Reason so the
// rendered waiting section can surface the likely typo to the user.
func (r *Runner) unmetDependencies(ctx context.Context, issue forges.Issue) ([]UnmetDep, error) {
	deps := parseDependencies(issue.Body, issue.Number)
	if len(deps) == 0 {
		return nil, nil
	}
	var unmet []UnmetDep
	for _, n := range deps {
		dep, err := r.Tracker.GetIssue(ctx, n)
		if errors.Is(err, forges.ErrNotFound) {
			unmet = append(unmet, UnmetDep{Number: n, Reason: depReasonNotFound})
			continue
		}
		if err != nil {
			return nil, err
		}
		if dep.State != "closed" {
			unmet = append(unmet, UnmetDep{Number: n, Reason: depReasonOpen})
		}
	}
	return unmet, nil
}
