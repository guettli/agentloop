package forgemirror

import (
	"database/sql"
	"errors"
	"fmt"
)

// ReplaceComments atomically replaces the full comment set for one parent
// (kind "issue" or "pr", number n) with the given slice, in a single
// transaction so a concurrent reader never sees a torn snapshot. It is written
// only from a comments-list GET, never from a single webhook delta. fetched_at
// is stamped with the mirror clock.
//
// The same transaction stamps the comments ResourceKey in forge_etags so a
// later CommentsPopulated read can distinguish "not mirrored yet" from
// "genuinely zero comments" — without that marker the CachedClient would
// re-fetch every comment-less issue on every tick (issue #349).
func (m *Mirror) ReplaceComments(kind string, n int, comments []CommentRow) error {
	parentKind := normalizeParentKind(kind)
	now := rfc3339(m.now())
	tx, err := m.db.Begin()
	if err != nil {
		return fmt.Errorf("forgemirror: begin ReplaceComments: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec(`DELETE FROM comments WHERE loop=? AND parent_kind=? AND parent_num=?`, m.loop, parentKind, n); err != nil {
		return fmt.Errorf("forgemirror: clear comments for %s/%d: %w", parentKind, n, err)
	}
	// INSERT OR REPLACE, not a bare INSERT: comments.id is a repo-global primary
	// key, but the DELETE above only clears THIS parent's rows. On GitHub an
	// issue and a PR share one number space and the same comment endpoint
	// (/issues/{n}/comments), so the same object can be mirrored under
	// parent_kind "issue" at one point and "pr" at another. A bare INSERT then
	// hits "UNIQUE constraint failed: comments.id" against the stale other-kind
	// row, failing the whole reconcile — which the dirty queue retries forever
	// (observed: single keys stuck at >6000 attempts, ~87% of all reconciles).
	// OR REPLACE re-parents the comment to the current kind so a kind-flip
	// self-heals instead of wedging the queue.
	stmt, err := tx.Prepare(`INSERT OR REPLACE INTO comments (loop, id, parent_kind, parent_num, author, body, created_at, updated_at, fetched_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return fmt.Errorf("forgemirror: prepare comment insert: %w", err)
	}
	defer func() { _ = stmt.Close() }()
	for _, c := range comments {
		if _, err := stmt.Exec(m.loop, c.ID, parentKind, n, c.Author, c.Body,
			rfc3339(c.CreatedAt), rfc3339(c.UpdatedAt), now); err != nil {
			return fmt.Errorf("forgemirror: insert comment %d: %w", c.ID, err)
		}
	}
	// Populated marker: keep in the same tx so a crash mid-populate cannot leave
	// "marker recorded, rows missing". An existing etag value (from a future
	// conditional-request wiring) is preserved.
	if _, err := tx.Exec(`
		INSERT INTO forge_etags (loop, resource_key, etag, fetched_at)
		VALUES (?, ?, '', ?)
		ON CONFLICT(loop, resource_key) DO UPDATE SET fetched_at=excluded.fetched_at`,
		m.loop, CommentsKey(parentKind, n).String(), now); err != nil {
		return fmt.Errorf("forgemirror: stamp populated marker for %s/%d: %w", parentKind, n, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("forgemirror: commit ReplaceComments: %w", err)
	}
	return nil
}

// ListIssueComments returns the mirrored comments for an issue, oldest first.
func (m *Mirror) ListIssueComments(n int) ([]CommentRow, error) {
	return m.listComments("issue", n)
}

// ListPRComments returns the mirrored comments for a PR, oldest first.
func (m *Mirror) ListPRComments(n int) ([]CommentRow, error) {
	return m.listComments("pr", n)
}

// CommentCount returns how many comment rows are stored for the parent.
func (m *Mirror) CommentCount(kind string, n int) (int, error) {
	var c int
	err := m.db.QueryRow(`SELECT COUNT(*) FROM comments WHERE loop=? AND parent_kind=? AND parent_num=?`,
		m.loop, normalizeParentKind(kind), n).Scan(&c)
	if err != nil {
		return 0, fmt.Errorf("forgemirror: count comments %s/%d: %w", kind, n, err)
	}
	return c, nil
}

// CommentsPopulated reports whether the comment list for parent (kind, n) has
// been fully populated by a prior ReplaceComments. The CachedClient uses it to
// serve an empty-but-mirrored set without a live GET — the distinction between
// "not mirrored yet" and "genuinely zero comments" that CommentCount alone
// cannot make (issue #349).
func (m *Mirror) CommentsPopulated(kind string, n int) (bool, error) {
	var one int
	err := m.db.QueryRow(`SELECT 1 FROM forge_etags WHERE loop=? AND resource_key=?`,
		m.loop, CommentsKey(normalizeParentKind(kind), n).String()).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("forgemirror: comments populated %s/%d: %w", kind, n, err)
	}
	return true, nil
}

func (m *Mirror) listComments(kind string, n int) ([]CommentRow, error) {
	rows, err := m.db.Query(`
		SELECT id, author, body, created_at, updated_at
		FROM comments WHERE loop=? AND parent_kind=? AND parent_num=? ORDER BY created_at, id`,
		m.loop, normalizeParentKind(kind), n)
	if err != nil {
		return nil, fmt.Errorf("forgemirror: list comments %s/%d: %w", kind, n, err)
	}
	defer func() { _ = rows.Close() }()
	var out []CommentRow
	for rows.Next() {
		var (
			c         CommentRow
			createdAt string
			updatedAt string
		)
		if err := rows.Scan(&c.ID, &c.Author, &c.Body, &createdAt, &updatedAt); err != nil {
			return nil, fmt.Errorf("forgemirror: scan comment: %w", err)
		}
		c.CreatedAt = parseTime(createdAt)
		c.UpdatedAt = parseTime(updatedAt)
		out = append(out, c)
	}
	return out, rows.Err()
}

func normalizeParentKind(kind string) string {
	if kind == "pr" {
		return "pr"
	}
	return "issue"
}
