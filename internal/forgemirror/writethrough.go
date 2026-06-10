package forgemirror

import "fmt"

// The setters below apply a caller's own just-issued mutation to an existing
// mirror row in place, with no forge GET. They are how CachedClient achieves
// read-your-own-writes: after forwarding a write to the forge, it applies the
// known change here so the next read observes it immediately. They are no-ops
// when the row is not yet mirrored (a MarkDirty + reconcile will fill it). They
// also advance fetched_at, but deliberately do NOT touch updated_at — the next
// authoritative reconcile (carrying the forge's new updated_at) still wins.

// SetIssueLabels overwrites an issue row's label snapshot.
func (m *Mirror) SetIssueLabels(n int, labels []string) error {
	return m.exec(`UPDATE issues SET labels_json=?, fetched_at=? WHERE number=?`,
		marshalLabels(labels), rfc3339(m.now()), n)
}

// SetIssueBody overwrites an issue row's body.
func (m *Mirror) SetIssueBody(n int, body string) error {
	return m.exec(`UPDATE issues SET body=?, fetched_at=? WHERE number=?`, body, rfc3339(m.now()), n)
}

// SetIssueState overwrites an issue row's state (e.g. "closed").
func (m *Mirror) SetIssueState(n int, state string) error {
	return m.exec(`UPDATE issues SET state=?, fetched_at=? WHERE number=?`, state, rfc3339(m.now()), n)
}

// SetPRLabels overwrites a PR row's label snapshot.
func (m *Mirror) SetPRLabels(n int, labels []string) error {
	return m.exec(`UPDATE prs SET labels_json=?, fetched_at=? WHERE number=?`,
		marshalLabels(labels), rfc3339(m.now()), n)
}

// SetPRState overwrites a PR row's state and merged flag (e.g. on a merge/close).
func (m *Mirror) SetPRState(n int, state string, merged bool) error {
	mv := 0
	if merged {
		mv = 1
	}
	return m.exec(`UPDATE prs SET state=?, merged=?, fetched_at=? WHERE number=?`, state, mv, rfc3339(m.now()), n)
}

func (m *Mirror) exec(query string, args ...any) error {
	if _, err := m.db.Exec(query, args...); err != nil {
		return fmt.Errorf("forgemirror: write-through: %w", err)
	}
	return nil
}
