// Package configdb is a SQLite-backed store for internal/config Repo/Prompt
// values — the v2 "config in the DB" surface described in issue #661.
//
// The store is a pure package: it opens the file, migrates the schema, and
// exposes CRUD entry points that speak the same *config.Repo / *config.Prompt
// structs the file-based loader produces. Daemon wiring is a separate step;
// this package intentionally does not touch any global state.
//
// See schema_v1.sql for the on-disk shape. Every column maps 1:1 to a field
// on config.Config or config.Prompt so a round-trip Upsert → LoadOne yields
// the same structs.
package configdb

import (
	"database/sql"
	"fmt"
	"time"

	_ "modernc.org/sqlite" // pure-Go sqlite driver, registered as "sqlite"
)

// openPragmas mirrors internal/forgemirror: WAL for lock-free concurrent
// readers, foreign_keys=ON so the ON DELETE CASCADE FKs actually cascade, and
// a busy timeout so a writer briefly blocked by another connection retries
// instead of failing immediately.
const openPragmas = "?_pragma=journal_mode(wal)&_pragma=foreign_keys(on)&_pragma=busy_timeout(5000)"

// Store is a handle to the configdb SQLite file. Safe for concurrent use;
// writes are serialised through a single connection so ON DELETE CASCADE and
// the multi-table UpsertRepo transaction cannot interleave with a reader
// mid-transaction.
type Store struct {
	db  *sql.DB
	now func() time.Time
}

// Open opens (creating if needed) the configdb file at path and migrates it
// to the current schema version. The caller is responsible for choosing the
// path; future daemon wiring will use <DataDir>/config.db.
func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", path+openPragmas)
	if err != nil {
		return nil, fmt.Errorf("configdb: open %s: %w", path, err)
	}
	// modernc's driver multiplexes one *sql.DB over many connections; WAL
	// makes concurrent readers safe, but a single write connection avoids
	// "database is locked" churn under the single-writer model.
	db.SetMaxOpenConns(1)
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("configdb: ping %s: %w", path, err)
	}
	if err := migrate(db); err != nil {
		_ = db.Close()
		return nil, err
	}
	return &Store{db: db, now: time.Now}, nil
}

// Close releases the underlying database handle.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// SchemaVersion returns the schema version recorded in the open database.
// Exposed for tests and diagnostics.
func (s *Store) SchemaVersion() (int, error) {
	return storedVersion(s.db)
}
