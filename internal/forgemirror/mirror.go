// Package forgemirror is a SQLite-backed mirror of the read-only forge state
// (issues, PRs, comments, label events, workflow runs) that agentloop's loop,
// webhook receiver and Web UI consume. It is the source of truth for read
// paths: the read path never issues a forge GET. All forge GETs are owned by
// the Reconciler (driven by webhook hints and loop-emitted hints for pending
// state) and by ColdSync / the hourly ResyncLists backstop.
//
// A webhook is a pure cache-invalidation hint: it marks the affected resource
// key dirty (MarkDirty) and the single per-loop Reconciler re-fetches it
// through the forge. Webhook payload bodies are never decoded into rows, so the
// forge GET is the only writer of authoritative state.
//
// See ISSUE-329.md for the full design.
package forgemirror

import (
	"database/sql"
	"fmt"
	"time"

	_ "modernc.org/sqlite" // pure-Go sqlite driver, registered as "sqlite"
)

// openPragmas configures WAL (lock-free concurrent readers), foreign-key
// enforcement and a busy timeout so a writer briefly blocked by another
// connection retries instead of failing immediately.
const openPragmas = "?_pragma=journal_mode(wal)&_pragma=foreign_keys(on)&_pragma=busy_timeout(5000)"

// Mirror is a per-loop handle to the SQLite mirror file. It is safe for
// concurrent use: WAL keeps readers lock-free, and all writes funnel through
// the Reconciler's single goroutine (see reconcile.go). The bare CRUD methods
// here do take the database lock, so direct concurrent writers would serialize
// on it; in normal operation only the Reconciler writes.
type Mirror struct {
	db         *sql.DB
	now        func() time.Time
	metrics    Metrics   // nil-tolerant; set via AttachMetrics
	lastVacuum time.Time // gates Compact's VACUUM to once per vacuumInterval
}

// Open opens (creating if needed) the mirror file at path and migrates it to
// the current schema version. The caller is responsible for choosing the path;
// daemon wiring uses <DataDir>/<loop-name>/forge.db.
func Open(path string) (*Mirror, error) {
	db, err := sql.Open("sqlite", path+openPragmas)
	if err != nil {
		return nil, fmt.Errorf("forgemirror: open %s: %w", path, err)
	}
	// modernc's driver multiplexes one *sql.DB over many connections; WAL makes
	// concurrent readers safe, but a single write connection avoids
	// "database is locked" churn under the single-writer model.
	db.SetMaxOpenConns(1)
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("forgemirror: ping %s: %w", path, err)
	}
	if err := migrate(db); err != nil {
		_ = db.Close()
		return nil, err
	}
	return &Mirror{db: db, now: time.Now}, nil
}

// Close releases the underlying database handle.
func (m *Mirror) Close() error {
	if m == nil || m.db == nil {
		return nil
	}
	return m.db.Close()
}

// SchemaVersion returns the schema version recorded in the open database.
// Exposed for tests and diagnostics.
func (m *Mirror) SchemaVersion() (int, error) {
	return storedVersion(m.db)
}
