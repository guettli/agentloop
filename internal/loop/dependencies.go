package loop

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"

	forges "github.com/git-pkgs/forge"

	"github.com/guettli/agentloop/internal/tracker"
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

// Dependency reasons reported by dependencyState. They show up verbatim in
// the rendered agentloop:waiting section ("#N (open)", "#N (not found)") so
// the user can tell the difference between a dependency that simply has not
// been closed yet and a likely typo'd issue number.
const (
	depReasonOpen     = "open"
	depReasonNotFound = "not found"
)

// stackMaxDepth caps how far the transitive cycle check walks the dependency
// graph. A real dependency chain rarely runs deeper than a handful of issues,
// so anything past this limit is almost certainly a cycle or pathologically
// linked graph — in either case we fall back to the base branch rather than
// risk stacking on an unbounded chain.
const stackMaxDepth = 16

// UnmetDep describes a single dependency that is blocking an issue from
// starting. Reason is one of depReasonOpen / depReasonNotFound.
type UnmetDep struct {
	Number int
	Reason string
}

// StackParent identifies a single open dependency PR that the dependent issue
// can stack on. Set by dependencyState when there is exactly one direct
// dependency whose code PR is open; nil otherwise. The stacked-PR start path
// uses Head as the branch to base the agent on and as the PR --base target;
// pollAutoMergeOne uses IssueNumber to look up the parent on retarget.
type StackParent struct {
	IssueNumber int
	PR          *tracker.PR
}

// DependencyState is the resolved view of an issue's "Depends on" lines used
// by both the start path and the auto-merge path. Unmet lists the deps that
// block the issue from starting; StackParent (when non-nil) names a single
// open dependency PR the issue's code PR should target instead of the
// configured base branch.
//
// Resolution rules per direct dep:
//   - issue not found (typo): contributes to Unmet, depReasonNotFound.
//   - issue closed: resolved, no Unmet entry, no StackParent contribution.
//   - issue open, no open code PR: contributes to Unmet, depReasonOpen.
//   - issue open, open code PR present: candidate stack parent.
//
// After classifying every direct dep:
//   - zero candidates → StackParent is nil; if Unmet is empty the issue may
//     start against the configured base branch normally.
//   - one candidate → StackParent is set; the issue may start stacked on it.
//   - more than one candidate → ambiguous (which branch to base on?). The
//     candidates are demoted to Unmet (depReasonOpen) so the issue keeps
//     waiting under the original start-gate semantics until all but one
//     have closed.
//   - any transitive cycle reaches the issue itself → StackParent is cleared
//     and the issue falls back to the base branch (the deps still contribute
//     to Unmet so the start-gate continues to apply normally).
type DependencyState struct {
	Unmet       []UnmetDep
	StackParent *StackParent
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

// dependencyState resolves the issue's "Depends on" lines into the start /
// auto-merge view documented on DependencyState. The merge-ordering gate in
// pollAutoMergeOne uses it via dependencyState too (open candidates count as
// "parent not yet merged"), so the two flows share one source of truth.
func (r *Runner) dependencyState(ctx context.Context, issue forges.Issue) (DependencyState, error) {
	deps := parseDependencies(issue.Body, issue.Number)
	if len(deps) == 0 {
		return DependencyState{}, nil
	}
	var (
		unmet      []UnmetDep
		candidates []*StackParent
	)
	branchPrefix := func(n int) string { return "issue-" + strconv.Itoa(n) + "-" }
	for _, n := range deps {
		dep, err := r.Tracker.GetIssue(ctx, n)
		if errors.Is(err, forges.ErrNotFound) {
			unmet = append(unmet, UnmetDep{Number: n, Reason: depReasonNotFound})
			continue
		}
		if err != nil {
			return DependencyState{}, err
		}
		if dep.State == "closed" {
			continue
		}
		pr, err := r.Tracker.FindPRByBranchPrefix(ctx, branchPrefix(n), r.acceptPR)
		if err != nil {
			return DependencyState{}, err
		}
		if pr == nil {
			unmet = append(unmet, UnmetDep{Number: n, Reason: depReasonOpen})
			continue
		}
		candidates = append(candidates, &StackParent{IssueNumber: n, PR: pr})
	}
	state := DependencyState{Unmet: unmet}
	switch len(candidates) {
	case 0:
		return state, nil
	case 1:
		state.StackParent = candidates[0]
	default:
		// Multiple direct deps have open PRs at the same time. The base
		// branch for the dependent's PR is now ambiguous (any of N options
		// would only stack on one), so we fall back to the original
		// start-gate behaviour: keep them as Unmet open deps until all but
		// one have closed. Stacking on a non-deterministic choice would be
		// worse than just waiting a little longer.
		for _, c := range candidates {
			state.Unmet = append(state.Unmet, UnmetDep{Number: c.IssueNumber, Reason: depReasonOpen})
		}
		sort.Slice(state.Unmet, func(i, j int) bool { return state.Unmet[i].Number < state.Unmet[j].Number })
		return state, nil
	}
	// Cycle check: walking up from the chosen parent must not reach issue
	// itself within stackMaxDepth hops. If it does (or the chain is
	// pathologically deep) we discard the parent and let the dependent open
	// against the base branch as usual — better an unstacked PR than a
	// circular link the forge would refuse to create.
	if state.StackParent != nil {
		if cyclic, err := r.detectStackCycle(ctx, issue.Number, state.StackParent.IssueNumber); err != nil {
			return DependencyState{}, err
		} else if cyclic {
			state.StackParent = nil
		}
	}
	return state, nil
}

// detectStackCycle reports whether walking the "Depends on" graph upward from
// start ever reaches self within stackMaxDepth hops. Direct parents only
// (parseDependencies output) — multi-parent ambiguity is already filtered
// out by dependencyState before this is called, so each step has at most one
// dependency to follow (we descend into the lowest-numbered parent for
// determinism). A cycle in the chain that does NOT pass through self is not
// reported — that is the ancestors' problem to resolve, and the dependent
// can still safely stack on the immediate parent.
func (r *Runner) detectStackCycle(ctx context.Context, self, start int) (bool, error) {
	visited := map[int]bool{}
	current := start
	for range stackMaxDepth {
		if current == self {
			return true, nil
		}
		if visited[current] {
			// Revisited a non-self ancestor: the chain has a cycle that
			// does not reach self. Bail out without reporting it.
			return false, nil
		}
		visited[current] = true
		issue, err := r.Tracker.GetIssue(ctx, current)
		if errors.Is(err, forges.ErrNotFound) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		// A non-allowlisted author's "Depends on" lines are not trusted
		// (#1596): a stranger could otherwise claim a cycle and keep an
		// allowlisted issue from stacking. The loop never works on such an
		// issue, so its PR can't be stacked on anything and the walk stops.
		if !r.loginAllowed(issue.Author.Login) {
			return false, nil
		}
		parents := parseDependencies(issue.Body, current)
		if len(parents) == 0 {
			return false, nil
		}
		for _, p := range parents {
			if p == self {
				return true, nil
			}
		}
		next := parents[0]
		for _, p := range parents {
			if p < next {
				next = p
			}
		}
		current = next
	}
	// Reached the depth cap without seeing self; treat as "too deep, do
	// not stack" — equivalent to a cycle for the caller's purposes.
	return true, nil
}

// stackAdvisory returns the text appended to the rendered agent prompt when
// the dependent issue is starting stacked on parent. The agent uses these
// instructions to (a) branch off the parent's head branch instead of the
// configured base, and (b) target the parent's head branch when opening its
// PR. agentloop retargets the PR back to the base branch automatically once
// the parent merges, so the agent does not have to track that itself.
func stackAdvisory(parent *StackParent) string {
	if parent == nil {
		return ""
	}
	return fmt.Sprintf(
		"\n\n---\n\n## agentloop: stacked PR\n\n"+
			"This issue declares `Depends on #%d`, and PR #%d for that issue "+
			"is still open. Stack your work on it instead of branching from "+
			"the configured base:\n\n"+
			"1. `git fetch origin %s` and base your new branch on `origin/%s`.\n"+
			"2. When opening your PR, set its base to `%s` (e.g. `--base %s`).\n\n"+
			"agentloop will retarget your PR back to the repository's default base "+
			"branch automatically once PR #%d merges, and will not merge your PR "+
			"before PR #%d has merged.\n",
		parent.IssueNumber, parent.PR.Number,
		parent.PR.Head, parent.PR.Head,
		parent.PR.Head, parent.PR.Head,
		parent.PR.Number, parent.PR.Number,
	)
}
