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

// importMarkerLoop namespaces the per-loop import markers inside forge_etags.
// "\x00import" cannot collide with a real loop: loop names are directory names
// and NUL is not a legal filename byte.
//
// The marker is PER LOOP and written inside that loop's copy transaction. An
// earlier version wrote one global marker after the whole pass, unconditionally
// -- so a transient failure on one legacy file (an I/O error, EACCES, a torn
// file) permanently marked that loop as imported-with-nothing, silently losing
// its comments, label events and etags with no retry. Per-loop and in-transaction
// makes it crash-atomic and retryable in the same stroke.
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
	var imported, skipped, already int
	for _, loop := range loops {
		path := filepath.Join(dataDir, loop, "forge.db")
		if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		done, err := importDone(store.db, loop)
		if err != nil {
			return err
		}
		if done {
			already++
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
	if imported > 0 || skipped > 0 {
		slog.Info("forgemirror: per-loop import pass complete; the old files are left in place for rollback",
			"component", "forgemirror", "imported", imported, "skipped", skipped, "already", already)
	}
	return nil
}

// importOneLoop copies one legacy file's rows in a single transaction, so a
// failure part-way leaves that loop absent rather than half-present.
func importOneLoop(dst *sql.DB, path, loop string) (int, error) {
	// Read-only: the legacy file is the rollback copy, so it must come back
	// byte-identical. openPragmas would set journal_mode(wal) on it.
	src, err := sql.Open("sqlite", path+"?mode=ro")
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
		// rewrite adapts a scanned row into the insert's argument list.
		rewrite func(vals []any) []any
	}{
		{
			name: "issues",
			sel:  `SELECT number, title, body, state, author, html_url, labels_json, updated_at, fetched_at, etag FROM issues`,
			ins: `INSERT OR REPLACE INTO issues (loop, number, title, body, body_preview, state, author, html_url, labels_json, updated_at, fetched_at, etag)
			      VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			rewrite: func(v []any) []any {
				// loop, number, title, body, body_preview, state, ...
				return append([]any{loop, v[0], v[1], v[2], BodyPreview(asString(v[2]))}, v[3:]...)
			},
		},
		{
			name: "prs",
			sel:  `SELECT number, state, merged, mergeability, head_branch, head_sha, base_branch, html_url, labels_json, updated_at, fetched_at, etag FROM prs`,
			ins: `INSERT OR REPLACE INTO prs (loop, number, state, merged, mergeability, head_branch, head_sha, base_branch, html_url, labels_json, updated_at, fetched_at, etag)
			      VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			rewrite: func(v []any) []any { return append([]any{loop}, v...) },
		},
		{
			name: "comments",
			sel:  `SELECT id, parent_kind, parent_num, author, body, created_at, updated_at, fetched_at FROM comments`,
			ins: `INSERT OR REPLACE INTO comments (loop, id, parent_kind, parent_num, author, body, created_at, updated_at, fetched_at)
			      VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			rewrite: func(v []any) []any { return append([]any{loop}, v...) },
		},
		{
			name: "label_events",
			sel:  `SELECT issue_num, name, action, created_at FROM label_events`,
			ins: `INSERT OR IGNORE INTO label_events (loop, issue_num, name, action, created_at)
			      VALUES (?, ?, ?, ?, ?)`,
			rewrite: func(v []any) []any { return append([]any{loop}, v...) },
		},
		{
			name:    "ci_status",
			sel:     `SELECT sha, branch, status, fetched_at FROM ci_status`,
			ins:     `INSERT OR REPLACE INTO ci_status (loop, sha, branch, status, fetched_at) VALUES (?, ?, ?, ?, ?)`,
			rewrite: func(v []any) []any { return append([]any{loop}, v...) },
		},
		{
			name:    "forge_etags",
			sel:     `SELECT resource_key, etag, fetched_at FROM forge_etags`,
			ins:     `INSERT OR REPLACE INTO forge_etags (loop, resource_key, etag, fetched_at) VALUES (?, ?, ?, ?)`,
			rewrite: func(v []any) []any { return append([]any{loop}, v...) },
		},
		{
			name:    "dirty_queue",
			sel:     `SELECT resource_key, dirty_at, attempts, last_error, seq FROM dirty_queue`,
			ins:     `INSERT OR REPLACE INTO dirty_queue (loop, resource_key, dirty_at, attempts, last_error, seq) VALUES (?, ?, ?, ?, ?, ?)`,
			rewrite: func(v []any) []any { return append([]any{loop}, v...) },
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
	// In the SAME transaction as the copies, so the two cannot disagree: a
	// crash between them used to leave "rows imported, marker absent", and the
	// next start would INSERT OR REPLACE over rows the daemon had since updated.
	if _, err := tx.Exec(
		`INSERT OR REPLACE INTO forge_etags (loop, resource_key, etag, fetched_at) VALUES (?, ?, '', '')`,
		importMarkerLoop, importMarkerKey(loop)); err != nil {
		return 0, fmt.Errorf("record import marker: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit import: %w", err)
	}
	return issueCount, nil
}

// importMarkerKey is the forge_etags resource_key recording that one loop's
// legacy file has been imported.
func importMarkerKey(loop string) string { return "per-loop-import/" + loop }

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
		args := rewrite(vals)
		if _, err := stmt.Exec(args...); err != nil {
			return 0, err
		}
		n++
	}
	return n, rows.Err()
}

// asString coaxes a scanned value into a string: the driver hands back []byte
// or string depending on the column, and BodyPreview needs a string.
func asString(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case []byte:
		return string(t)
	default:
		return ""
	}
}

func importDone(db *sql.DB, loop string) (bool, error) {
	var one int
	err := db.QueryRow(`SELECT 1 FROM forge_etags WHERE loop=? AND resource_key=?`,
		importMarkerLoop, importMarkerKey(loop)).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("forgemirror: probe import marker: %w", err)
	}
	return true, nil
}
