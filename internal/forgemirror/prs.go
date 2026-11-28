package forgemirror

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
)

// UpsertPR writes row, stamping fetched_at with the mirror clock. Like
// UpsertIssue it honours the updated_at monotonic guard. Returns whether a row
// was written.
func (m *Mirror) UpsertPR(row PRRow) (written bool, err error) {
	now := rfc3339(m.now())
	var etag any
	if row.ETag != "" {
		etag = row.ETag
	}
	merged := 0
	if row.Merged {
		merged = 1
	}
	res, err := m.db.Exec(`
		INSERT INTO prs (loop, number, state, merged, mergeability, head_branch, head_sha, base_branch, html_url, author, labels_json, updated_at, fetched_at, etag)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(loop, number) DO UPDATE SET
			state=excluded.state, merged=excluded.merged, mergeability=excluded.mergeability,
			head_branch=excluded.head_branch, head_sha=excluded.head_sha,
			base_branch=excluded.base_branch, html_url=excluded.html_url,
			author=CASE WHEN excluded.author <> '' THEN excluded.author ELSE prs.author END,
			labels_json=excluded.labels_json, updated_at=excluded.updated_at,
			fetched_at=excluded.fetched_at, etag=excluded.etag
		WHERE excluded.updated_at > prs.updated_at`,
		m.loop, row.Number, row.State, merged, row.Mergeability, row.HeadBranch, row.HeadSHA,
		row.BaseBranch, row.HTMLURL, row.Author, marshalLabels(row.Labels), rfc3339(row.UpdatedAt), now, etag)
	if err != nil {
		return false, fmt.Errorf("forgemirror: upsert pr %d: %w", row.Number, err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		// The updated_at guard rejected the row, but a PR's author never
		// changes, so a known login is always safe to fill in. Without this a
		// row mirrored before schema v8 would stay author-less (and so be
		// re-resolved live on every lookup) until the PR itself next changed.
		if err := m.BackfillPRAuthor(row.Number, row.Author); err != nil {
			return false, err
		}
	}
	return n > 0, nil
}

func (m *Mirror) scanPR(scan func(...any) error) (PRRow, error) {
	var (
		row       PRRow
		merged    int
		labels    string
		updatedAt string
		fetchedAt string
		etag      sql.NullString
	)
	if err := scan(&row.Number, &row.State, &merged, &row.Mergeability, &row.HeadBranch,
		&row.HeadSHA, &row.BaseBranch, &row.HTMLURL, &row.Author, &labels, &updatedAt, &fetchedAt, &etag); err != nil {
		return PRRow{}, err
	}
	row.Merged = merged != 0
	row.Labels = unmarshalLabels(labels)
	row.UpdatedAt = parseTime(updatedAt)
	row.FetchedAt = parseTime(fetchedAt)
	row.ETag = etag.String
	return row, nil
}

const prSelect = `SELECT number, state, merged, mergeability, head_branch, head_sha, base_branch, html_url, author, labels_json, updated_at, fetched_at, etag FROM prs`

// GetPR returns the mirrored PR row for n, or ErrNotFound.
func (m *Mirror) GetPR(n int) (PRRow, error) {
	row, err := m.scanPR(m.db.QueryRow(prSelect+` WHERE loop=? AND number=?`, m.loop, n).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return PRRow{}, ErrNotFound
	}
	if err != nil {
		return PRRow{}, fmt.Errorf("forgemirror: get pr %d: %w", n, err)
	}
	return row, nil
}

// ListPRsByLabel returns every open PR carrying label.
func (m *Mirror) ListPRsByLabel(label string) ([]PRRow, error) {
	rows, err := m.db.Query(prSelect+` WHERE loop=? AND state='open' ORDER BY number`, m.loop)
	if err != nil {
		return nil, fmt.Errorf("forgemirror: list prs by label %q: %w", label, err)
	}
	defer func() { _ = rows.Close() }()
	var out []PRRow
	for rows.Next() {
		row, err := m.scanPR(rows.Scan)
		if err != nil {
			return nil, fmt.Errorf("forgemirror: scan pr: %w", err)
		}
		if slices.Contains(row.Labels, label) {
			out = append(out, row)
		}
	}
	return out, rows.Err()
}

// ListOpenPRsByBranchPrefix returns every open PR whose head branch starts
// with prefix, lowest number first (empty, not ErrNotFound, when none match).
// It returns all matches rather than the first because the caller filters on
// the PR author: a stranger's PR on a matching branch must not hide the
// allowlisted one behind it (guettli/agentloop#1596).
func (m *Mirror) ListOpenPRsByBranchPrefix(prefix string) ([]PRRow, error) {
	rows, err := m.db.Query(prSelect+` WHERE loop=? AND state='open' AND head_branch LIKE ? ORDER BY number`, m.loop, prefix+"%")
	if err != nil {
		return nil, fmt.Errorf("forgemirror: find pr by prefix %q: %w", prefix, err)
	}
	defer func() { _ = rows.Close() }()
	var out []PRRow
	for rows.Next() {
		row, err := m.scanPR(rows.Scan)
		if err != nil {
			return nil, fmt.Errorf("forgemirror: scan pr: %w", err)
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// BackfillPRAuthor records author on PR n's row when the row exists and does
// not know its author yet. A PR's author never changes, so this needs no
// updated_at guard; it lets a listing that already carries authors fix up rows
// mirrored before schema v8 without inserting rows for PRs nobody looked up.
func (m *Mirror) BackfillPRAuthor(n int, author string) error {
	if author == "" {
		return nil
	}
	if _, err := m.db.Exec(`UPDATE prs SET author=? WHERE loop=? AND number=? AND author=''`, author, m.loop, n); err != nil {
		return fmt.Errorf("forgemirror: backfill pr %d author: %w", n, err)
	}
	return nil
}

// DeletePR removes the PR and all its associated comments, etags, and dirty queue
// items from the mirror database.
func (m *Mirror) DeletePR(n int) error {
	tx, err := m.db.Begin()
	if err != nil {
		return fmt.Errorf("forgemirror: begin DeletePR: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec(`DELETE FROM prs WHERE loop=? AND number=?`, m.loop, n); err != nil {
		return fmt.Errorf("forgemirror: delete pr %d: %w", n, err)
	}
	if _, err := tx.Exec(`DELETE FROM comments WHERE loop=? AND parent_kind='pr' AND parent_num=?`, m.loop, n); err != nil {
		return fmt.Errorf("forgemirror: delete comments for pr %d: %w", n, err)
	}

	keys := []string{
		PRKey(n).String(),
		CommentsKey("pr", n).String(),
		PRCIKey(n).String(),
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
		return fmt.Errorf("forgemirror: commit DeletePR: %w", err)
	}
	return nil
}
