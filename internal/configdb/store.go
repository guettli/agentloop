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
	"errors"
	"fmt"
	"time"

	_ "modernc.org/sqlite" // pure-Go sqlite driver, registered as "sqlite"
)

// Both handles share the same base pragmas: WAL for lock-free concurrent
// readers, foreign_keys=ON so the ON DELETE CASCADE FKs actually cascade, and
// a busy timeout so a connection briefly blocked by another retries instead of
// failing immediately.
const basePragmas = "?_pragma=journal_mode(wal)&_pragma=foreign_keys(on)&_pragma=busy_timeout(5000)"

// writePragmas add _txlock=immediate so the write handle's BeginTx emits
// BEGIN IMMEDIATE and grabs the write lock up front rather than on the first
// write statement. Combined with the single-connection write pool this keeps
// writers from ever racing for the WAL write lock (and so never see
// "database is locked" between in-process writers).
const writePragmas = basePragmas + "&_txlock=immediate"

// readPragmas are the base pragmas; readers never BEGIN, so they need no txlock.
const readPragmas = basePragmas

// readPoolSize caps the read handle's connection pool. WAL lets these readers
// run concurrently with each other and with the single writer, so concurrent
// HTTP handlers no longer serialise through one connection.
const readPoolSize = 10

// Store is a handle to the configdb SQLite file. Safe for concurrent use. It
// keeps two *sql.DB handles onto the same file: writes funnel through a
// single-connection write handle (so ON DELETE CASCADE and the multi-table
// UpsertRepo transaction stay strictly serialised and never collide on the WAL
// write lock), while reads scale across a separate multi-connection read pool
// that WAL lets run concurrently with each other and with the writer.
type Store struct {
	write *sql.DB
	read  *sql.DB
	now   func() time.Time
}

// Open opens (creating if needed) the configdb file at path and migrates it
// to the current schema version. The caller is responsible for choosing the
// path; future daemon wiring will use <DataDir>/config.db.
func Open(path string) (*Store, error) {
	// The write handle is opened (and migrated) first: migrations are writes
	// and create the file plus its -wal/-shm sidecars, so the read handle
	// below always attaches to an already-initialised database.
	write, err := sql.Open("sqlite", path+writePragmas)
	if err != nil {
		return nil, fmt.Errorf("configdb: open %s: %w", path, err)
	}
	// A single write connection serialises writers inside Go's pool (bounded
	// only by ctx) so they never contend for SQLite's single WAL writer.
	write.SetMaxOpenConns(1)
	if err := write.Ping(); err != nil {
		_ = write.Close()
		return nil, fmt.Errorf("configdb: ping %s: %w", path, err)
	}
	if err := migrate(write); err != nil {
		_ = write.Close()
		return nil, err
	}

	read, err := sql.Open("sqlite", path+readPragmas)
	if err != nil {
		_ = write.Close()
		return nil, fmt.Errorf("configdb: open %s (read): %w", path, err)
	}
	read.SetMaxOpenConns(readPoolSize)
	read.SetMaxIdleConns(readPoolSize)
	if err := read.Ping(); err != nil {
		_ = read.Close()
		_ = write.Close()
		return nil, fmt.Errorf("configdb: ping %s (read): %w", path, err)
	}

	return &Store{write: write, read: read, now: time.Now}, nil
}

// Close releases both underlying database handles, joining their errors so a
// failure to close one does not mask the other.
func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	var errs []error
	if s.read != nil {
		errs = append(errs, s.read.Close())
	}
	if s.write != nil {
		errs = append(errs, s.write.Close())
	}
	return errors.Join(errs...)
}

// SchemaVersion returns the schema version recorded in the open database.
// Exposed for tests and diagnostics. It reads through the read handle for
// consistency with the other read paths.
func (s *Store) SchemaVersion() (int, error) {
	return storedVersion(s.read)
}
