package forgemirror

import "fmt"

// UpsertWorkflowRun writes a workflow run keyed on (workflow_id, head_sha) so
// only the latest run per workflow per commit is kept, matching
// tracker.GetCIStatus's "first seen wins" reduction. fetched_at is stamped with
// the mirror clock.
func (m *Mirror) UpsertWorkflowRun(row WorkflowRunRow) error {
	now := rfc3339(m.now())
	_, err := m.db.Exec(`
		INSERT INTO workflow_runs (workflow_id, workflow_name, head_sha, branch, run_id, status, conclusion, html_url, fetched_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(workflow_id, head_sha) DO UPDATE SET
			workflow_name=excluded.workflow_name, branch=excluded.branch,
			run_id=excluded.run_id, status=excluded.status,
			conclusion=excluded.conclusion, html_url=excluded.html_url,
			fetched_at=excluded.fetched_at`,
		row.WorkflowID, row.WorkflowName, row.HeadSHA, row.Branch, row.RunID,
		row.Status, row.Conclusion, row.HTMLURL, now)
	if err != nil {
		return fmt.Errorf("forgemirror: upsert workflow run %d: %w", row.WorkflowID, err)
	}
	return nil
}

// ReplaceWorkflowRuns swaps the full set of runs recorded for one head SHA in a
// single transaction. The Reconciler writes the result of a per-head CI GET
// through here so a re-list never leaves a stale run behind for the commit.
func (m *Mirror) ReplaceWorkflowRuns(headSHA string, runs []WorkflowRunRow) error {
	now := rfc3339(m.now())
	tx, err := m.db.Begin()
	if err != nil {
		return fmt.Errorf("forgemirror: begin ReplaceWorkflowRuns: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`DELETE FROM workflow_runs WHERE head_sha=?`, headSHA); err != nil {
		return fmt.Errorf("forgemirror: clear workflow runs for %s: %w", headSHA, err)
	}
	stmt, err := tx.Prepare(`INSERT OR REPLACE INTO workflow_runs (workflow_id, workflow_name, head_sha, branch, run_id, status, conclusion, html_url, fetched_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return fmt.Errorf("forgemirror: prepare workflow-run insert: %w", err)
	}
	defer func() { _ = stmt.Close() }()
	for _, r := range runs {
		if _, err := stmt.Exec(r.WorkflowID, r.WorkflowName, headSHA, r.Branch, r.RunID,
			r.Status, r.Conclusion, r.HTMLURL, now); err != nil {
			return fmt.Errorf("forgemirror: insert workflow run %d: %w", r.WorkflowID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("forgemirror: commit ReplaceWorkflowRuns: %w", err)
	}
	return nil
}

// ListWorkflowRuns returns the runs mirrored for a head SHA.
func (m *Mirror) ListWorkflowRuns(headSHA string) ([]WorkflowRunRow, error) {
	rows, err := m.db.Query(`
		SELECT workflow_id, workflow_name, head_sha, branch, run_id, status, conclusion, html_url
		FROM workflow_runs WHERE head_sha=? ORDER BY workflow_id`, headSHA)
	if err != nil {
		return nil, fmt.Errorf("forgemirror: list workflow runs for %s: %w", headSHA, err)
	}
	defer func() { _ = rows.Close() }()
	var out []WorkflowRunRow
	for rows.Next() {
		var r WorkflowRunRow
		if err := rows.Scan(&r.WorkflowID, &r.WorkflowName, &r.HeadSHA, &r.Branch,
			&r.RunID, &r.Status, &r.Conclusion, &r.HTMLURL); err != nil {
			return nil, fmt.Errorf("forgemirror: scan workflow run: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// CountWorkflowRuns returns how many runs are mirrored for a head SHA, used as
// the "populated" signal for the GetCIStatus read path.
func (m *Mirror) CountWorkflowRuns(headSHA string) (int, error) {
	var c int
	if err := m.db.QueryRow(`SELECT COUNT(*) FROM workflow_runs WHERE head_sha=?`, headSHA).Scan(&c); err != nil {
		return 0, fmt.Errorf("forgemirror: count workflow runs for %s: %w", headSHA, err)
	}
	return c, nil
}
