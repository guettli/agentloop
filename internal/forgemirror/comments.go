package forgemirror

import (
	"fmt"
)

// ReplaceComments atomically replaces the full comment set for one parent
// (kind "issue" or "pr", number n) with the given slice, in a single
// transaction so a concurrent reader never sees a torn snapshot. It is written
// only from a comments-list GET, never from a single webhook delta. fetched_at
// is stamped with the mirror clock.
func (m *Mirror) ReplaceComments(kind string, n int, comments []CommentRow) error {
	parentKind := normalizeParentKind(kind)
	now := rfc3339(m.now())
	tx, err := m.db.Begin()
	if err != nil {
		return fmt.Errorf("forgemirror: begin ReplaceComments: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec(`DELETE FROM comments WHERE parent_kind=? AND parent_num=?`, parentKind, n); err != nil {
		return fmt.Errorf("forgemirror: clear comments for %s/%d: %w", parentKind, n, err)
	}
	stmt, err := tx.Prepare(`INSERT INTO comments (id, parent_kind, parent_num, author, body, created_at, updated_at, fetched_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return fmt.Errorf("forgemirror: prepare comment insert: %w", err)
	}
	defer func() { _ = stmt.Close() }()
	for _, c := range comments {
		if _, err := stmt.Exec(c.ID, parentKind, n, c.Author, c.Body,
			rfc3339(c.CreatedAt), rfc3339(c.UpdatedAt), now); err != nil {
			return fmt.Errorf("forgemirror: insert comment %d: %w", c.ID, err)
		}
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

// CommentCount returns how many comment rows are stored for the parent. The
// CachedClient uses it to distinguish "no comments mirrored yet" (count 0, key
// not populated) from "the forge has zero comments" — see the snapshot-diff
// caveat in ISSUE-329.md. It pairs with HasComments.
func (m *Mirror) CommentCount(kind string, n int) (int, error) {
	var c int
	err := m.db.QueryRow(`SELECT COUNT(*) FROM comments WHERE parent_kind=? AND parent_num=?`,
		normalizeParentKind(kind), n).Scan(&c)
	if err != nil {
		return 0, fmt.Errorf("forgemirror: count comments %s/%d: %w", kind, n, err)
	}
	return c, nil
}

func (m *Mirror) listComments(kind string, n int) ([]CommentRow, error) {
	rows, err := m.db.Query(`
		SELECT id, author, body, created_at, updated_at
		FROM comments WHERE parent_kind=? AND parent_num=? ORDER BY created_at, id`,
		normalizeParentKind(kind), n)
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
