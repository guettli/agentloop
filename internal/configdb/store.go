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

// writePragmas mirrors internal/forgemirror: WAL for lock-free concurrent
// readers, foreign_keys=ON so the ON DELETE CASCADE FKs actually cascade, and
// a busy timeout so a writer briefly blocked by another connection retries
// instead of failing immediately. _txlock=immediate makes every BeginTx emit
// BEGIN IMMEDIATE, taking the write lock up front so a transaction cannot
// deadlock while upgrading a read lock to a write lock.
const writePragmas = "?_pragma=journal_mode(wal)&_pragma=foreign_keys(on)&_pragma=busy_timeout(5000)&_txlock=immediate"

// readPragmas is writePragmas without _txlock: reads never BEGIN, and WAL lets
// many of them run concurrently with each other and with the single writer.
const readPragmas = "?_pragma=journal_mode(wal)&_pragma=foreign_keys(on)&_pragma=busy_timeout(5000)"

// readMaxConns caps the read pool. WAL permits many concurrent readers, so the
// webui HTTP handlers no longer serialise through a single connection.
const readMaxConns = 10

// Store is a handle to the configdb SQLite file. Safe for concurrent use.
// Writes funnel through a single-connection write handle so they stay
// serialised (ON DELETE CASCADE and the multi-table UpsertRepo transaction
// cannot interleave, and in-process writers queue inside Go's pool instead of
// racing on SQLite's single WAL writer lock), while reads run on a separate
// WAL read pool so concurrent HTTP handlers do not serialise behind one
// another.
type Store struct {
	write *sql.DB
	read  *sql.DB
	now   func() time.Time
}

// Open opens (creating if needed) the configdb file at path and migrates it
// to the current schema version. The caller is responsible for choosing the
// path; future daemon wiring will use <DataDir>/config.db.
func Open(path string) (*Store, error) {
	// The write handle takes a single connection: all writes queue inside Go's
	// pool instead of racing on SQLite's single WAL writer lock, so in-process
	// writers never see "database is locked". migrate() runs on it because
	// migrations are writes and create the file plus its -wal/-shm siblings.
	write, err := sql.Open("sqlite", path+writePragmas)
	if err != nil {
		return nil, fmt.Errorf("configdb: open %s: %w", path, err)
	}
	write.SetMaxOpenConns(1)
	if err := write.Ping(); err != nil {
		_ = write.Close()
		return nil, fmt.Errorf("configdb: ping %s: %w", path, err)
	}
	if err := migrate(write); err != nil {
		_ = write.Close()
		return nil, err
	}

	// The read handle opens a pool of connections onto the same file. WAL lets
	// them read concurrently with each other and with the single writer, so
	// the webui HTTP handlers no longer serialise through one connection.
	read, err := sql.Open("sqlite", path+readPragmas)
	if err != nil {
		_ = write.Close()
		return nil, fmt.Errorf("configdb: open %s (read): %w", path, err)
	}
	read.SetMaxOpenConns(readMaxConns)
	read.SetMaxIdleConns(readMaxConns)
	if err := read.Ping(); err != nil {
		_ = read.Close()
		_ = write.Close()
		return nil, fmt.Errorf("configdb: ping %s (read): %w", path, err)
	}
	return &Store{write: write, read: read, now: time.Now}, nil
}

// Close releases the underlying database handles, joining any errors so
// neither handle's Close is dropped.
func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	var errs []error
	if s.read != nil {
		if err := s.read.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if s.write != nil {
		if err := s.write.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// SchemaVersion returns the schema version recorded in the open database.
// Exposed for tests and diagnostics.
func (s *Store) SchemaVersion() (int, error) {
	return storedVersion(s.read)
}
