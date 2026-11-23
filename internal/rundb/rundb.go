// Package rundb keeps a durable copy of every run's RunStore files in Postgres
// (agentloop#1516 C2): the prompt, the acpx-config, the output.json and stderr
// streams and the session snapshot. The leader's data volume stays the working
// copy every reader uses; this copy is what survives losing that volume.
// CloudNativePG archives the database to S3, so a new leader on an empty
// volume restores the run files from here (RestoreMissing) instead of
// starting without them.
//
// A file is stored as numbered chunks (run_file: dir, name, seq, data), which
// is what lets a stream be appended while it is written and still be read back
// byte for byte. dir is the run directory relative to the data directory
// (runstore.RunRef.Path, or the run-sess-<session> sibling for a snapshot).
package rundb

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// chunkBytes bounds one stored chunk: a Put splits at it, and a streaming
// Writer flushes at flushBytes, well below it.
const chunkBytes = 1 << 20

// flushBytes and flushInterval decide when a streaming Writer turns buffered
// bytes into a chunk row: whichever comes first. Bigger chunks compress better
// (TOAST compresses values above ~2 KiB); the interval bounds how much of a
// live stream exists only in the leader's memory.
const (
	flushBytes    = 256 << 10
	flushInterval = 2 * time.Second
)

// opTimeout bounds one database round trip so a stuck database cannot block a
// worker's RPC forever; the file copy on the volume is written regardless.
const opTimeout = 30 * time.Second

//go:embed schema_v*.sql
var schemaFS embed.FS

// schemaVersions lists the migrations in order; schema_v<N>.sql brings the
// database from N-1 to N.
var schemaVersions = []int{1}

// DB is the Postgres-backed copy of the run files.
type DB struct {
	pool *pgxpool.Pool
}

// Open connects to dsn and brings the schema up to date.
func Open(ctx context.Context, dsn string) (*DB, error) {
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return nil, fmt.Errorf("rundb: connect: %w", err)
	}
	d := &DB{pool: pool}
	if err := d.migrate(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return d, nil
}

// Close releases the connection pool.
func (d *DB) Close() { d.pool.Close() }

func (d *DB) migrate(ctx context.Context) error {
	tx, err := d.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("rundb: migrate: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// One leader runs at a time, but a rollout briefly overlaps two pods:
	// serialise migrations on a transaction-scoped advisory lock.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(1516002)`); err != nil {
		return fmt.Errorf("rundb: migrate lock: %w", err)
	}
	if _, err := tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS rundb_schema (version integer NOT NULL)`); err != nil {
		return fmt.Errorf("rundb: migrate: %w", err)
	}
	var current int
	if err := tx.QueryRow(ctx, `SELECT coalesce(max(version), 0) FROM rundb_schema`).Scan(&current); err != nil {
		return fmt.Errorf("rundb: migrate: %w", err)
	}
	latest := schemaVersions[len(schemaVersions)-1]
	if current > latest {
		return fmt.Errorf("rundb: database schema v%d is newer than this binary (v%d); refusing to use it", current, latest)
	}
	for _, v := range schemaVersions {
		if v <= current {
			continue
		}
		sql, err := schemaFS.ReadFile(fmt.Sprintf("schema_v%d.sql", v))
		if err != nil {
			return fmt.Errorf("rundb: migrate v%d: %w", v, err)
		}
		if _, err := tx.Exec(ctx, string(sql)); err != nil {
			return fmt.Errorf("rundb: migrate v%d: %w", v, err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO rundb_schema (version) VALUES ($1)`, v); err != nil {
			return fmt.Errorf("rundb: migrate v%d: %w", v, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("rundb: migrate: %w", err)
	}
	return nil
}

// validKey refuses a dir/name that could name a file outside its run
// directory when RestoreMissing writes it back.
func validKey(dir, name string) error {
	if dir == "" || path.IsAbs(dir) || path.Clean(dir) != dir || strings.HasPrefix(dir, "../") || dir == ".." || strings.Contains(dir, `\`) {
		return fmt.Errorf("rundb: invalid run dir %q", dir)
	}
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
		return fmt.Errorf("rundb: invalid file name %q", name)
	}
	return nil
}

// PutFile replaces the stored copy of dir/name with everything r yields, in
// one transaction: a reader never sees half of it.
func (d *DB) PutFile(dir, name string, r io.Reader) error {
	if err := validKey(dir, name); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
	defer cancel()
	tx, err := d.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("rundb: put %s/%s: %w", dir, name, err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `DELETE FROM run_file WHERE dir = $1 AND name = $2`, dir, name); err != nil {
		return fmt.Errorf("rundb: put %s/%s: %w", dir, name, err)
	}
	buf := make([]byte, chunkBytes)
	for seq := 0; ; seq++ {
		n, rerr := io.ReadFull(r, buf)
		// Always store chunk 0, so an empty file exists as one empty row.
		if n > 0 || seq == 0 {
			if _, err := tx.Exec(ctx, `INSERT INTO run_file (dir, name, seq, data) VALUES ($1, $2, $3, $4)`,
				dir, name, seq, buf[:n]); err != nil {
				return fmt.Errorf("rundb: put %s/%s: %w", dir, name, err)
			}
		}
		if errors.Is(rerr, io.EOF) || errors.Is(rerr, io.ErrUnexpectedEOF) {
			break
		}
		if rerr != nil {
			return fmt.Errorf("rundb: put %s/%s: read: %w", dir, name, rerr)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("rundb: put %s/%s: %w", dir, name, err)
	}
	return nil
}

// copyFile streams the chunks of dir/name into w in order, one row at a time.
func (d *DB) copyFile(ctx context.Context, dir, name string, w io.Writer) (bool, error) {
	rows, err := d.pool.Query(ctx, `SELECT data FROM run_file WHERE dir = $1 AND name = $2 ORDER BY seq`, dir, name)
	if err != nil {
		return false, fmt.Errorf("rundb: read %s/%s: %w", dir, name, err)
	}
	defer rows.Close()
	found := false
	for rows.Next() {
		found = true
		var chunk []byte
		if err := rows.Scan(&chunk); err != nil {
			return false, fmt.Errorf("rundb: read %s/%s: %w", dir, name, err)
		}
		if _, err := w.Write(chunk); err != nil {
			return false, err
		}
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("rundb: read %s/%s: %w", dir, name, err)
	}
	return found, nil
}

// FileKey names one stored file.
type FileKey struct {
	Dir  string
	Name string
}

// List returns every stored file, sorted.
func (d *DB) List(ctx context.Context) ([]FileKey, error) {
	rows, err := d.pool.Query(ctx, `SELECT DISTINCT dir, name FROM run_file ORDER BY dir, name`)
	if err != nil {
		return nil, fmt.Errorf("rundb: list: %w", err)
	}
	keys, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (FileKey, error) {
		var k FileKey
		err := row.Scan(&k.Dir, &k.Name)
		return k, err
	})
	if err != nil {
		return nil, fmt.Errorf("rundb: list: %w", err)
	}
	return keys, nil
}

// has reports whether dir/name is stored.
func (d *DB) has(ctx context.Context, dir, name string) (bool, error) {
	var ok bool
	err := d.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM run_file WHERE dir = $1 AND name = $2)`, dir, name).Scan(&ok)
	if err != nil {
		return false, fmt.Errorf("rundb: has %s/%s: %w", dir, name, err)
	}
	return ok, nil
}

// NewWriter starts a fresh stored copy of dir/name, dropping any previous one
// (like os.Create truncating the file), and returns a writer that appends to
// it. Bytes are buffered and stored as a chunk every flushBytes or
// flushInterval; Close stores the rest.
func (d *DB) NewWriter(dir, name string) (io.WriteCloser, error) {
	if err := validKey(dir, name); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
	defer cancel()
	tx, err := d.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("rundb: create %s/%s: %w", dir, name, err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `DELETE FROM run_file WHERE dir = $1 AND name = $2`, dir, name); err != nil {
		return nil, fmt.Errorf("rundb: create %s/%s: %w", dir, name, err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO run_file (dir, name, seq, data) VALUES ($1, $2, 0, ''::bytea)`, dir, name); err != nil {
		return nil, fmt.Errorf("rundb: create %s/%s: %w", dir, name, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("rundb: create %s/%s: %w", dir, name, err)
	}
	return &writer{d: d, dir: dir, name: name, seq: 1, lastFlush: time.Now()}, nil
}

type writer struct {
	d         *DB
	dir, name string
	seq       int
	buf       []byte
	lastFlush time.Time
}

func (w *writer) Write(p []byte) (int, error) {
	w.buf = append(w.buf, p...)
	if len(w.buf) >= flushBytes || time.Since(w.lastFlush) >= flushInterval {
		if err := w.flush(); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

func (w *writer) flush() error {
	w.lastFlush = time.Now()
	if len(w.buf) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
	defer cancel()
	if _, err := w.d.pool.Exec(ctx, `INSERT INTO run_file (dir, name, seq, data) VALUES ($1, $2, $3, $4)`,
		w.dir, w.name, w.seq, w.buf); err != nil {
		return fmt.Errorf("rundb: append %s/%s: %w", w.dir, w.name, err)
	}
	w.seq++
	w.buf = w.buf[:0]
	return nil
}

func (w *writer) Close() error { return w.flush() }

// logger is the package's slog component tag.
func logger() *slog.Logger { return slog.With("component", "rundb") }
