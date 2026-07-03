package forgemirror

import "fmt"

// The setters below apply a caller's own just-issued mutation to an existing
// mirror row in place, with no forge GET. They are how CachedClient achieves
// read-your-own-writes: after forwarding a write to the forge, it applies the
// known change here so the next read observes it immediately. They are no-ops
// when the row is not yet mirrored (a MarkDirty + reconcile will fill it).
//
// The setters below advance fetched_at AND updated_at to "now". Bumping
// updated_at matters because downstream caches (notably the label-events sync
// marker in CachedClient.ListIssueLabelEvents) key off it: without a bump, a
// self-authored label change would leave the marker matching the pre-change
// timestamp and serve stale label events on the next call. A later
// authoritative reconcile still wins — UpsertIssue replaces updated_at with
// the forge's value — so at most this bumps the mirror's clock a moment
// ahead of the forge's, which the next reconcile corrects.

// SetIssueLabels overwrites an issue row's label snapshot.
func (m *Mirror) SetIssueLabels(n int, labels []string) error {
	now := rfc3339(m.now())
	return m.exec(`UPDATE issues SET labels_json=?, fetched_at=?, updated_at=? WHERE number=?`,
		marshalLabels(labels), now, now, n)
}

// SetIssueBody overwrites an issue row's body.
func (m *Mirror) SetIssueBody(n int, body string) error {
	now := rfc3339(m.now())
	return m.exec(`UPDATE issues SET body=?, fetched_at=?, updated_at=? WHERE number=?`, body, now, now, n)
}

// SetIssueState overwrites an issue row's state (e.g. "closed").
func (m *Mirror) SetIssueState(n int, state string) error {
	now := rfc3339(m.now())
	return m.exec(`UPDATE issues SET state=?, fetched_at=?, updated_at=? WHERE number=?`, state, now, now, n)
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
