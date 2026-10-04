package forgemirror

import "database/sql"

// PRNumberByHeadSHA returns the open PR whose head commit is sha. It backs the
// webhook CI-event resolver (mapping a status/check head SHA to a PR). ok is
// false when no open PR matches.
func (m *Mirror) PRNumberByHeadSHA(sha string) (int, bool) {
	if sha == "" {
		return 0, false
	}
	var n int
	err := m.db.QueryRow(`SELECT number FROM prs WHERE loop=? AND head_sha=? AND state='open' ORDER BY number LIMIT 1`, m.loop, sha).Scan(&n)
	if err == sql.ErrNoRows || err != nil {
		return 0, false
	}
	return n, true
}

// PRNumberByBranch returns the open PR whose head branch is branch, as a
// fallback when a CI event carries a branch but the SHA does not match a
// mirrored head (e.g. the PR row predates the latest push).
func (m *Mirror) PRNumberByBranch(branch string) (int, bool) {
	if branch == "" {
		return 0, false
	}
	var n int
	err := m.db.QueryRow(`SELECT number FROM prs WHERE loop=? AND head_branch=? AND state='open' ORDER BY number LIMIT 1`, m.loop, branch).Scan(&n)
	if err == sql.ErrNoRows || err != nil {
		return 0, false
	}
	return n, true
}

// ResolvePR is the PRResolver the webhook layer expects: try the SHA first,
// then the branch. Suitable to pass directly as webhook.PRResolver.
func (m *Mirror) ResolvePR(sha, branch string) (int, bool) {
	if n, ok := m.PRNumberByHeadSHA(sha); ok {
		return n, true
	}
	return m.PRNumberByBranch(branch)
}
