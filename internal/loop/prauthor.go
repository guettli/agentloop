package loop

import (
	"context"
	"log/slog"
	"strconv"
	"sync"

	"github.com/guettli/agentloop/internal/tracker"
)

// acceptPR is the tracker.PRAcceptFunc every lookup that maps a PR to an issue
// by its head branch passes (guettli/agentloop#1596). A branch named
// "issue-42-x" proves nothing: anyone can open a fork PR from one, and the PR
// it resolves to drives the CI gate, the review lane, the feedback poll,
// auto-merge and the stack advisory. So a PR is only the issue's PR when the
// account that opened it is on the allowlist (Usernames ∪ BotUsernames) — the
// same bar an issue author has to clear. An allowlisted user's fork PR is fine:
// the check is on who opened it, not where the branch lives.
//
// The tracker skips a rejected PR and keeps scanning, so a stranger's PR cannot
// hide the allowlisted one behind it.
func (r *Runner) acceptPR(pr tracker.PR) bool {
	if r.loginAllowed(pr.Author) {
		return true
	}
	r.noteSkippedPR(pr)
	return false
}

// allowedOpenPRs is ListOpenPRs narrowed to PRs acceptPR admits. Every sweep
// that maps open PRs to issues by head branch (the code-PR reaper, the
// ci-failure fix-in-flight guard, the misnamed-branch check) goes through it,
// so they all share acceptPR's notion of whose PR can belong to an issue.
func (r *Runner) allowedOpenPRs(ctx context.Context) ([]tracker.PR, error) {
	prs, err := r.Tracker.ListOpenPRs(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]tracker.PR, 0, len(prs))
	for _, pr := range prs {
		if r.acceptPR(pr) {
			out = append(out, pr)
		}
	}
	return out, nil
}

// skippedPRsLogged remembers which (repo, PR, author) skips were already
// logged. It is package-level because a fresh Runner is built every tick, and
// the lookups run several times per tick: without it a stranger's open PR would
// log a line on every probe for as long as it stays open. One entry per
// distinct skipped PR for the life of the process is a negligible cost.
var skippedPRsLogged sync.Map

// noteSkippedPR logs, once per PR and author, that a PR was not mapped to an
// issue because its author is not allowlisted.
func (r *Runner) noteSkippedPR(pr tracker.PR) {
	key := r.Repo.Name + "#" + strconv.Itoa(pr.Number) + "@" + pr.Author
	if _, seen := skippedPRsLogged.LoadOrStore(key, struct{}{}); seen {
		return
	}
	author := pr.Author
	if author == "" {
		author = "(unknown)"
	}
	slog.Warn("ignoring PR whose author is not on the allowlist; it will not be treated as an issue's PR",
		"component", "pr-author", "loop", r.Repo.Name, "pr", pr.Number,
		"author", author, "branch", pr.Head)
}
