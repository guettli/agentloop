package forgemirror

import "fmt"

// The setters below apply a caller's own just-issued mutation to an existing
// mirror row in place, with no forge GET. They are how CachedClient achieves
// read-your-own-writes: after forwarding a write to the forge, it applies the
// known change here so the next read observes it immediately. They are no-ops
// when the row is not yet mirrored (a MarkDirty + reconcile will fill it).
//
// The issue setters advance fetched_at only, never updated_at. updated_at is
// the forge's authoritative clock, and two things compare against it: the
// UpsertIssue monotonic guard (excluded.updated_at > issues.updated_at) and the
// reconcile stale-drop (mirrorRegistry.suppressAsSelfEcho). Stamping it with the
// local wall clock here poisons both: a sub-second local "now" sits numerically
// ahead of the forge's next same-second updated_at, so the authoritative state
// is rejected as "older" — permanently, even by the hourly resync — until a
// later forge edit advances updated_at past the local bump (issue #1092).
//
// The one thing that relied on the bump — the ListIssueLabelEvents sync marker,
// which keys off updated_at to tell "changed" from "unchanged" — is now
// invalidated explicitly by CachedClient.SetLabels (DeleteETag(LabelEventsKey))
// on the self-authored path, so a self-authored label change still re-fetches
// its timeline without corrupting the authoritative clock.

// SetIssueLabels overwrites an issue row's label snapshot.
func (m *Mirror) SetIssueLabels(n int, labels []string) error {
	return m.exec(`UPDATE issues SET labels_json=?, fetched_at=? WHERE loop=? AND number=?`,
		marshalLabels(labels), rfc3339(m.now()), m.loop, n)
}

// SetIssueBody overwrites an issue row's body, and the derived preview with
// it. The two must move together: readers take the preview from the column
// now, so leaving it behind would show a stale first line against a fresh
// body (issue #1452).
func (m *Mirror) SetIssueBody(n int, body string) error {
	return m.exec(`UPDATE issues SET body=?, body_preview=?, fetched_at=? WHERE loop=? AND number=?`,
		body, BodyPreview(body), rfc3339(m.now()), m.loop, n)
}

// SetIssueState overwrites an issue row's state (e.g. "closed").
func (m *Mirror) SetIssueState(n int, state string) error {
	return m.exec(`UPDATE issues SET state=?, fetched_at=? WHERE loop=? AND number=?`, state, rfc3339(m.now()), m.loop, n)
}

// SetPRLabels overwrites a PR row's label snapshot.
func (m *Mirror) SetPRLabels(n int, labels []string) error {
	return m.exec(`UPDATE prs SET labels_json=?, fetched_at=? WHERE loop=? AND number=?`,
		marshalLabels(labels), rfc3339(m.now()), m.loop, n)
}

// SetPRState overwrites a PR row's state and merged flag (e.g. on a merge/close).
func (m *Mirror) SetPRState(n int, state string, merged bool) error {
	mv := 0
	if merged {
		mv = 1
	}
	return m.exec(`UPDATE prs SET state=?, merged=?, fetched_at=? WHERE loop=? AND number=?`, state, mv, rfc3339(m.now()), m.loop, n)
}

func (m *Mirror) exec(query string, args ...any) error {
	if _, err := m.db.Exec(query, args...); err != nil {
		return fmt.Errorf("forgemirror: write-through: %w", err)
	}
	return nil
}
