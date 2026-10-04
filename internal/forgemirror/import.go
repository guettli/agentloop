package forgemirror

import (
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
)

// importMarkerKey records, in the shared database itself, that the one-time
// import from the old per-loop files has run. Kept in forge_etags under the
// reserved loop name "\x00import" so it needs no schema of its own and cannot
// collide with a real loop (loop names are directory names).
const importMarkerLoop = "\x00import"

// ImportPerLoopFiles copies every <dataDir>/<loop>/forge.db into the shared
// database under its loop name. It is the one-time migration for the
// one-database-for-all-repos change (issue #1452).
//
// Deliberately NOT destructive: the per-loop files are left exactly where they
// are. That is the rollback story -- the previous release reads them and has
// never heard of the shared file, so reverting the image needs no data move.
// The cost is a few megabytes of duplication until someone deletes them by
// hand (the gitops loop, the largest, is 7.4 MB).
//
// Idempotent via a marker row: a second call is a no-op, so this can sit
// unconditionally in the startup path.
func ImportPerLoopFiles(store *Store, dataDir string, loops []string) error {
	done, err := importDone(store.db)
	if err != nil {
		return err
	}
	if done {
		return nil
	}
	var imported, skipped int
	for _, loop := range loops {
		path := filepath.Join(dataDir, loop, "forge.db")
		if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		n, err := importOneLoop(store.db, path, loop)
		if err != nil {
			// One unreadable legacy file must not block the others, nor the
			// daemon: that loop simply starts with an empty mirror and refills
			// from the forge, which is the pre-mirror behaviour.
			slog.Warn("forgemirror: skipping legacy mirror; this loop starts cold and refills from the forge",
				"component", "forgemirror", "loop", loop, "path", path, "err", err)
			skipped++
			continue
		}
		slog.Info("forgemirror: imported legacy per-loop mirror",
			"component", "forgemirror", "loop", loop, "issues", n)
		imported++
	}
	if err := markImportDone(store.db); err != nil {
		return err
	}
	slog.Info("forgemirror: per-loop import complete; the old files are left in place for rollback",
		"component", "forgemirror", "imported", imported, "skipped", skipped)
	return nil
}

// importOneLoop copies one legacy file's rows in a single transaction, so a
// failure part-way leaves that loop absent rather than half-present.
func importOneLoop(dst *sql.DB, path, loop string) (int, error) {
	src, err := sql.Open("sqlite", path+openPragmas)
	if err != nil {
		return 0, fmt.Errorf("open legacy %s: %w", path, err)
	}
	defer func() { _ = src.Close() }()
	src.SetMaxOpenConns(1)
	if err := src.Ping(); err != nil {
		return 0, fmt.Errorf("ping legacy %s: %w", path, err)
	}

	tx, err := dst.Begin()
	if err != nil {
		return 0, fmt.Errorf("begin import: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Column lists are spelled out rather than SELECT *: the legacy shape is
	// fixed and known (schema v5), and an explicit list fails loudly if it ever
	// is not what we think, instead of silently shifting values between columns.
	//
	// body_preview is recomputed rather than copied. A v4-era row may carry an
	// empty one, and computing here means the imported rows never depend on the
	// backfill having run.
	copies := []struct {
		name string
		sel  string
		ins  string
		// rewrite adapts a scanned row before insert; nil means pass through.
		rewrite func(vals []any) []any
	}{
		{
			name: "issues",
			sel:  `SELECT number, title, body, state, author, html_url, labels_json, updated_at, fetched_at, etag FROM issues`,
			ins: `INSERT OR REPLACE INTO issues (loop, number, title, body, body_preview, state, author, html_url, labels_json, updated_at, fetched_at, etag)
			      VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			rewrite: func(v []any) []any {
				body, _ := derefString(v[2])
				// loop, number, title, body, body_preview, state, ...
				return append([]any{loop, v[0], v[1], v[2], BodyPreview(body)}, v[3:]...)
			},
		},
		{
			name: "prs",
			sel:  `SELECT number, state, merged, mergeability, head_branch, head_sha, base_branch, html_url, labels_json, updated_at, fetched_at, etag FROM prs`,
			ins: `INSERT OR REPLACE INTO prs (loop, number, state, merged, mergeability, head_branch, head_sha, base_branch, html_url, labels_json, updated_at, fetched_at, etag)
			      VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		},
		{
			name: "comments",
			sel:  `SELECT id, parent_kind, parent_num, author, body, created_at, updated_at, fetched_at FROM comments`,
			ins: `INSERT OR REPLACE INTO comments (loop, id, parent_kind, parent_num, author, body, created_at, updated_at, fetched_at)
			      VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		},
		{
			name: "label_events",
			sel:  `SELECT issue_num, name, action, created_at FROM label_events`,
			ins: `INSERT OR IGNORE INTO label_events (loop, issue_num, name, action, created_at)
			      VALUES (?, ?, ?, ?, ?)`,
		},
		{
			name: "ci_status",
			sel:  `SELECT sha, branch, status, fetched_at FROM ci_status`,
			ins:  `INSERT OR REPLACE INTO ci_status (loop, sha, branch, status, fetched_at) VALUES (?, ?, ?, ?, ?)`,
		},
		{
			name: "forge_etags",
			sel:  `SELECT resource_key, etag, fetched_at FROM forge_etags`,
			ins:  `INSERT OR REPLACE INTO forge_etags (loop, resource_key, etag, fetched_at) VALUES (?, ?, ?, ?)`,
		},
		{
			name: "dirty_queue",
			sel:  `SELECT resource_key, dirty_at, attempts, last_error, seq FROM dirty_queue`,
			ins:  `INSERT OR REPLACE INTO dirty_queue (loop, resource_key, dirty_at, attempts, last_error, seq) VALUES (?, ?, ?, ?, ?, ?)`,
		},
	}

	issueCount := 0
	for _, c := range copies {
		n, err := copyTable(src, tx, c.sel, c.ins, loop, c.rewrite)
		if err != nil {
			return 0, fmt.Errorf("copy %s: %w", c.name, err)
		}
		if c.name == "issues" {
			issueCount = n
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit import: %w", err)
	}
	return issueCount, nil
}

// copyTable streams one legacy table into the shared database, prefixing each
// row with the loop name (or letting rewrite reshape it).
func copyTable(src *sql.DB, tx *sql.Tx, sel, ins, loop string, rewrite func([]any) []any) (int, error) {
	rows, err := src.Query(sel)
	if err != nil {
		return 0, err
	}
	defer func() { _ = rows.Close() }()
	cols, err := rows.Columns()
	if err != nil {
		return 0, err
	}
	stmt, err := tx.Prepare(ins)
	if err != nil {
		return 0, err
	}
	defer func() { _ = stmt.Close() }()

	n := 0
	for rows.Next() {
		holders := make([]any, len(cols))
		vals := make([]any, len(cols))
		for i := range holders {
			holders[i] = &vals[i]
		}
		if err := rows.Scan(holders...); err != nil {
			return 0, err
		}
		args := append([]any{loop}, vals...)
		if rewrite != nil {
			args = rewrite(vals)
		}
		if _, err := stmt.Exec(args...); err != nil {
			return 0, err
		}
		n++
	}
	return n, rows.Err()
}

// derefString coaxes a scanned value into a string. The driver hands back
// []byte or string depending on the column, and the preview needs a string.
func derefString(v any) (string, bool) {
	switch t := v.(type) {
	case string:
		return t, true
	case []byte:
		return string(t), true
	default:
		return "", false
	}
}

func importDone(db *sql.DB) (bool, error) {
	var one int
	err := db.QueryRow(`SELECT 1 FROM forge_etags WHERE loop=? AND resource_key='per-loop-import'`,
		importMarkerLoop).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("forgemirror: probe import marker: %w", err)
	}
	return true, nil
}

func markImportDone(db *sql.DB) error {
	if _, err := db.Exec(`INSERT OR REPLACE INTO forge_etags (loop, resource_key, etag, fetched_at) VALUES (?, 'per-loop-import', '', '')`,
		importMarkerLoop); err != nil {
		return fmt.Errorf("forgemirror: record import marker: %w", err)
	}
	return nil
}
