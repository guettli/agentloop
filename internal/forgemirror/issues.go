package forgemirror

import (
	"database/sql"
	"errors"
	"fmt"
)

// ErrNotFound is returned by the Get* methods when no row exists for the key.
// Callers (CachedClient) treat it as a cache miss, not a hard error.
var ErrNotFound = errors.New("forgemirror: row not found")

// UpsertIssue writes row, stamping fetched_at with the mirror clock. It honours
// the updated_at monotonic guard: a row whose incoming updated_at is older than
// the stored one is left unchanged, so a slow out-of-order forge GET cannot
// regress a newer snapshot. Returns whether a row was actually written.
func (m *Mirror) UpsertIssue(row IssueRow) (written bool, err error) {
	now := rfc3339(m.now())
	var etag any
	if row.ETag != "" {
		etag = row.ETag
	}
	res, err := m.db.Exec(`
		INSERT INTO issues (number, title, body, state, author, html_url, labels_json, updated_at, fetched_at, etag)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(number) DO UPDATE SET
			title=excluded.title, body=excluded.body, state=excluded.state,
			author=excluded.author, html_url=excluded.html_url,
			labels_json=excluded.labels_json, updated_at=excluded.updated_at,
			fetched_at=excluded.fetched_at, etag=excluded.etag
		WHERE excluded.updated_at > issues.updated_at`,
		row.Number, row.Title, row.Body, row.State, row.Author, row.HTMLURL,
		marshalLabels(row.Labels), rfc3339(row.UpdatedAt), now, etag)
	if err != nil {
		return false, fmt.Errorf("forgemirror: upsert issue %d: %w", row.Number, err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// GetIssue returns the mirrored issue row for n, or ErrNotFound.
func (m *Mirror) GetIssue(n int) (IssueRow, error) {
	var (
		row       IssueRow
		labels    string
		updatedAt string
		fetchedAt string
		etag      sql.NullString
	)
	err := m.db.QueryRow(`
		SELECT number, title, body, state, author, html_url, labels_json, updated_at, fetched_at, etag
		FROM issues WHERE number=?`, n).
		Scan(&row.Number, &row.Title, &row.Body, &row.State, &row.Author, &row.HTMLURL,
			&labels, &updatedAt, &fetchedAt, &etag)
	if err == sql.ErrNoRows {
		return IssueRow{}, ErrNotFound
	}
	if err != nil {
		return IssueRow{}, fmt.Errorf("forgemirror: get issue %d: %w", n, err)
	}
	row.Labels = unmarshalLabels(labels)
	row.UpdatedAt = parseTime(updatedAt)
	row.FetchedAt = parseTime(fetchedAt)
	row.ETag = etag.String
	return row, nil
}

// ListIssuesByLabel returns the mirrored issues carrying label. When openOnly
// is true, only issues in state "open" are returned. The label set is matched
// against the JSON snapshot in labels_json.
func (m *Mirror) ListIssuesByLabel(label string, openOnly bool) ([]IssueRow, error) {
	q := `SELECT number, title, body, state, author, html_url, labels_json, updated_at, fetched_at, etag FROM issues`
	var args []any
	if openOnly {
		q += ` WHERE state='open'`
	}
	q += ` ORDER BY number`
	rows, err := m.db.Query(q, args...)
	if err != nil {
		return nil, fmt.Errorf("forgemirror: list issues by label %q: %w", label, err)
	}
	defer func() { _ = rows.Close() }()

	var out []IssueRow
	for rows.Next() {
		var (
			row       IssueRow
			labels    string
			updatedAt string
			fetchedAt string
			etag      sql.NullString
		)
		if err := rows.Scan(&row.Number, &row.Title, &row.Body, &row.State, &row.Author,
			&row.HTMLURL, &labels, &updatedAt, &fetchedAt, &etag); err != nil {
			return nil, fmt.Errorf("forgemirror: scan issue: %w", err)
		}
		row.Labels = unmarshalLabels(labels)
		if !containsString(row.Labels, label) {
			continue
		}
		row.UpdatedAt = parseTime(updatedAt)
		row.FetchedAt = parseTime(fetchedAt)
		row.ETag = etag.String
		out = append(out, row)
	}
	return out, rows.Err()
}

// ListIssues returns every mirrored issue, unfiltered by label. When openOnly
// is true, only issues in state "open" are returned. The reverse-deps
// reconcile flow uses it to walk every issue once per tick (issue #333).
func (m *Mirror) ListIssues(openOnly bool) ([]IssueRow, error) {
	q := `SELECT number, title, body, state, author, html_url, labels_json, updated_at, fetched_at, etag FROM issues`
	if openOnly {
		q += ` WHERE state='open'`
	}
	q += ` ORDER BY number`
	rows, err := m.db.Query(q)
	if err != nil {
		return nil, fmt.Errorf("forgemirror: list issues: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []IssueRow
	for rows.Next() {
		var (
			row       IssueRow
			labels    string
			updatedAt string
			fetchedAt string
			etag      sql.NullString
		)
		if err := rows.Scan(&row.Number, &row.Title, &row.Body, &row.State, &row.Author,
			&row.HTMLURL, &labels, &updatedAt, &fetchedAt, &etag); err != nil {
			return nil, fmt.Errorf("forgemirror: scan issue: %w", err)
		}
		row.Labels = unmarshalLabels(labels)
		row.UpdatedAt = parseTime(updatedAt)
		row.FetchedAt = parseTime(fetchedAt)
		row.ETag = etag.String
		out = append(out, row)
	}
	return out, rows.Err()
}

func containsString(ss []string, want string) bool {
	for _, s := range ss {
		if s == want {
			return true
		}
	}
	return false
}
