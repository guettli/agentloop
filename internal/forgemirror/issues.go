package forgemirror

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
)

// ErrNotFound is returned by the Get* methods when no row exists for the key.
// Callers (CachedClient) treat it as a cache miss, not a hard error.
var ErrNotFound = errors.New("forgemirror: row not found")

// ErrDeleted is returned by the Fetcher when the issue or PR has been deleted
// from the upstream forge.
var ErrDeleted = errors.New("forgemirror: resource deleted on forge")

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
		INSERT INTO issues (loop, number, title, body, body_preview, state, author, html_url, labels_json, updated_at, fetched_at, etag)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(loop, number) DO UPDATE SET
			title=excluded.title, body=excluded.body,
			body_preview=excluded.body_preview, state=excluded.state,
			author=excluded.author, html_url=excluded.html_url,
			labels_json=excluded.labels_json, updated_at=excluded.updated_at,
			fetched_at=excluded.fetched_at, etag=excluded.etag
		WHERE excluded.updated_at > issues.updated_at`,
		m.loop, row.Number, row.Title, row.Body, BodyPreview(row.Body), row.State, row.Author, row.HTMLURL,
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
		SELECT number, title, body, body_preview, state, author, html_url, labels_json, updated_at, fetched_at, etag
		FROM issues WHERE loop=? AND number=?`, m.loop, n).
		Scan(&row.Number, &row.Title, &row.Body, &row.BodyPreview, &row.State, &row.Author, &row.HTMLURL,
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
	q := `SELECT number, title, body, state, author, html_url, labels_json, updated_at, fetched_at, etag FROM issues WHERE loop=?`
	if openOnly {
		q += ` AND state='open'`
	}
	q += ` ORDER BY number`
	rows, err := m.db.Query(q, m.loop)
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
		if !slices.Contains(row.Labels, label) {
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
	q := `SELECT number, title, body, state, author, html_url, labels_json, updated_at, fetched_at, etag FROM issues WHERE loop=?`
	if openOnly {
		q += ` AND state='open'`
	}
	q += ` ORDER BY number`
	rows, err := m.db.Query(q, m.loop)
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

// DeleteIssue removes the issue and all its associated comments, label events,
// etags and dirty queue items from the mirror database.
func (m *Mirror) DeleteIssue(n int) error {
	tx, err := m.db.Begin()
	if err != nil {
		return fmt.Errorf("forgemirror: begin DeleteIssue: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec(`DELETE FROM issues WHERE loop=? AND number=?`, m.loop, n); err != nil {
		return fmt.Errorf("forgemirror: delete issue %d: %w", n, err)
	}
	if _, err := tx.Exec(`DELETE FROM comments WHERE loop=? AND parent_kind='issue' AND parent_num=?`, m.loop, n); err != nil {
		return fmt.Errorf("forgemirror: delete comments for issue %d: %w", n, err)
	}
	if _, err := tx.Exec(`DELETE FROM label_events WHERE loop=? AND issue_num=?`, m.loop, n); err != nil {
		return fmt.Errorf("forgemirror: delete label events for issue %d: %w", n, err)
	}

	keys := []string{
		IssueKey(n).String(),
		CommentsKey("issue", n).String(),
		LabelEventsKey(n).String(),
	}
	for _, k := range keys {
		if _, err := tx.Exec(`DELETE FROM forge_etags WHERE loop=? AND resource_key=?`, m.loop, k); err != nil {
			return fmt.Errorf("forgemirror: delete etag %s: %w", k, err)
		}
		if _, err := tx.Exec(`DELETE FROM dirty_queue WHERE loop=? AND resource_key=?`, m.loop, k); err != nil {
			return fmt.Errorf("forgemirror: delete dirty_queue %s: %w", k, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("forgemirror: commit DeleteIssue: %w", err)
	}
	return nil
}

// IssueSummary is the body-free projection of an issue row: everything a
// list/row view needs, with the one-line BodyPreview standing in for the body.
type IssueSummary struct {
	Number      int
	Title       string
	State       string
	Labels      []string
	BodyPreview string

	// FetchedAt is when the mirror last refreshed this row. Carried because the
	// SSE change digest no longer sees the body: a human editing an issue body
	// on the forge, with no label change and no new run, would otherwise flip
	// nothing the poller hashes and leave an open issue page stale (the #907
	// failure class). Every body write bumps fetched_at, so folding it into the
	// digest restores that signal without putting the body back on the wire.
	FetchedAt string
}

// GetIssueSummary reads one issue WITHOUT its body. This is the read the event
// poller and the loop view use, once per issue per sweep; selecting the body
// there made modernc.org/sqlite's columnText the daemon's largest single
// allocator (issue #1452). Callers that genuinely render the markdown -- the
// issue detail page and the plan-diff view -- use GetIssue instead.
func (m *Mirror) GetIssueSummary(n int) (IssueSummary, error) {
	var (
		out    IssueSummary
		labels string
	)
	err := m.db.QueryRow(`
		SELECT number, title, state, labels_json, body_preview, fetched_at
		FROM issues WHERE loop=? AND number=?`, m.loop, n).
		Scan(&out.Number, &out.Title, &out.State, &labels, &out.BodyPreview, &out.FetchedAt)
	if err == sql.ErrNoRows {
		return IssueSummary{}, ErrNotFound
	}
	if err != nil {
		return IssueSummary{}, fmt.Errorf("forgemirror: get issue summary %d: %w", n, err)
	}
	out.Labels = unmarshalLabels(labels)
	return out, nil
}

// ListIssueSummaries returns the body-free projection of the named issues, in
// as few queries as possible.
//
// This exists to kill an N+1. The web UI's read path walked each issue
// directory and asked for one summary apiece, so a sweep of production's 1,671
// issues was 1,671 point queries -- four times per five-second tick, since
// tickDashboard's three helpers (Summaries, RecentIssues, WaitingForYou) and
// tickIssuesAndRuns each sweep every loop. One query per loop makes that 11.
//
// Takes the numbers the caller actually wants rather than returning the whole
// loop. That matters: the mirror is never pruned of issues (Compact only
// touches comments), so its issues table grows monotonically while the caller
// only ever walks what is on disk. An unbounded read would start out faster
// than the point path and then invert into a regression in the one metric
// #1452 is about -- measured at 5.6x the allocations once the mirror holds 10x
// the filesystem. Bounding it by the caller's set keeps the win permanent and
// makes the batch read exactly what the point reads would have.
//
// Returned keyed by issue number. A number with no mirrored row is simply
// absent from the map, which the caller must treat as a miss rather than as a
// reason to retry a point query against the same table.
func (m *Mirror) ListIssueSummaries(numbers []int) (map[int]IssueSummary, error) {
	out := map[int]IssueSummary{}
	if len(numbers) == 0 {
		return out, nil
	}
	// Chunked rather than one giant IN list: SQLITE_MAX_VARIABLE_NUMBER is
	// 32766 on current SQLite but 999 on older builds, and this must not
	// depend on which the driver was compiled against. 500 keeps a production
	// loop at four queries instead of 1,671.
	const chunk = 500
	for start := 0; start < len(numbers); start += chunk {
		end := min(start+chunk, len(numbers))
		batch := numbers[start:end]
		args := make([]any, 0, len(batch)+1)
		args = append(args, m.loop)
		placeholders := make([]byte, 0, len(batch)*2)
		for i, n := range batch {
			if i > 0 {
				placeholders = append(placeholders, ',')
			}
			placeholders = append(placeholders, '?')
			args = append(args, n)
		}
		if err := m.appendIssueSummaries(out, string(placeholders), args); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// appendIssueSummaries runs one chunk of ListIssueSummaries into out.
func (m *Mirror) appendIssueSummaries(out map[int]IssueSummary, placeholders string, args []any) error {
	rows, err := m.db.Query(`
		SELECT number, title, state, labels_json, body_preview, fetched_at
		FROM issues WHERE loop=? AND number IN (`+placeholders+`)`, args...)
	if err != nil {
		return fmt.Errorf("forgemirror: list issue summaries: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var (
			s      IssueSummary
			labels string
		)
		if err := rows.Scan(&s.Number, &s.Title, &s.State, &labels, &s.BodyPreview, &s.FetchedAt); err != nil {
			return fmt.Errorf("forgemirror: scan issue summary: %w", err)
		}
		s.Labels = unmarshalLabels(labels)
		out[s.Number] = s
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("forgemirror: iterate issue summaries: %w", err)
	}
	return nil
}
