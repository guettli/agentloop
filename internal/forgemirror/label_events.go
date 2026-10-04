package forgemirror

import "fmt"

// AppendLabelEvents inserts label events for issue n, ignoring duplicates by
// the UNIQUE(issue_num, created_at, name, action) natural key so re-fetching an
// overlapping timeline is idempotent. Events are fed only from a forge GET.
func (m *Mirror) AppendLabelEvents(n int, events []LabelEventRow) error {
	if len(events) == 0 {
		return nil
	}
	tx, err := m.db.Begin()
	if err != nil {
		return fmt.Errorf("forgemirror: begin AppendLabelEvents: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.Prepare(`INSERT OR IGNORE INTO label_events (loop, issue_num, name, action, created_at) VALUES (?, ?, ?, ?, ?)`)
	if err != nil {
		return fmt.Errorf("forgemirror: prepare label-event insert: %w", err)
	}
	defer func() { _ = stmt.Close() }()
	for _, e := range events {
		if _, err := stmt.Exec(m.loop, n, e.Name, e.Action, rfc3339(e.CreatedAt)); err != nil {
			return fmt.Errorf("forgemirror: insert label event: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("forgemirror: commit AppendLabelEvents: %w", err)
	}
	return nil
}

// ListIssueLabelEvents returns the chronological (oldest-first) label events
// mirrored for issue n.
func (m *Mirror) ListIssueLabelEvents(n int) ([]LabelEventRow, error) {
	rows, err := m.db.Query(`
		SELECT name, action, created_at FROM label_events
		WHERE loop=? AND issue_num=? ORDER BY created_at, rowid_`, m.loop, n)
	if err != nil {
		return nil, fmt.Errorf("forgemirror: list label events for %d: %w", n, err)
	}
	defer func() { _ = rows.Close() }()
	var out []LabelEventRow
	for rows.Next() {
		var (
			e         LabelEventRow
			createdAt string
		)
		if err := rows.Scan(&e.Name, &e.Action, &createdAt); err != nil {
			return nil, fmt.Errorf("forgemirror: scan label event: %w", err)
		}
		e.CreatedAt = parseTime(createdAt)
		out = append(out, e)
	}
	return out, rows.Err()
}

// CountLabelEvents returns how many label-event rows exist for the issue. The
// CachedClient uses a non-zero count as the "populated" signal for the
// ListIssueLabelEvents read path.
func (m *Mirror) CountLabelEvents(n int) (int, error) {
	var c int
	if err := m.db.QueryRow(`SELECT COUNT(*) FROM label_events WHERE loop=? AND issue_num=?`, m.loop, n).Scan(&c); err != nil {
		return 0, fmt.Errorf("forgemirror: count label events for %d: %w", n, err)
	}
	return c, nil
}
