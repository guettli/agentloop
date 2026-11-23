// Package rundb keeps a durable copy of every run's RunStore files in Postgres
// (agentloop#1516 C2): the prompt, the acpx-config, the output.json and stderr
// streams and the session snapshot. The leader's data volume stays the working
// copy every reader uses; this copy is what survives losing that volume.
// CloudNativePG archives the database to S3, so a new leader on an empty
// volume restores the run files from here (RestoreMissing) instead of
// starting without them.
//
// A file is stored as numbered chunks of one generation (see schema_v1.sql),
// which lets a stream be appended while it is written and lets a newer copy
// replace an older one without a stale writer interfering. dir is the run
// directory relative to the data directory (runstore.RunRef.Path, or the
// run-sess-<session> sibling for a snapshot).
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
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// chunkBytes bounds one stored chunk of a Put.
const chunkBytes = 1 << 20

// stmtTimeout bounds one database round trip. A whole Put or stream has no
// overall deadline (a large snapshot takes as long as it takes); only each
// statement must make progress.
const stmtTimeout = 30 * time.Second

// openTimeout bounds connecting and migrating at startup, so an unreachable
// database is an error rather than a hang.
const openTimeout = 30 * time.Second

// maxConns caps the pool. Streams write from their own goroutines, so a slow
// database queues them here, never in a worker's RPC.
const maxConns = 8

//go:embed schema_v*.sql
var schemaFS embed.FS

// schemaVersions lists the migrations in order; schema_v<N>.sql brings the
// database from N-1 to N.
var schemaVersions = []int{1}

// DB is the Postgres-backed copy of the run files.
type DB struct {
	pool *pgxpool.Pool

	// Background copies (mirror.go): the newest claim per file, the
	// goroutines Close waits for, and the shutdown signal. ctx is what the
	// background copies run on; Close cancels it.
	mu        sync.Mutex
	counter   uint64
	latest    map[string]uint64
	wg        sync.WaitGroup
	isClosing bool
	missed    bool
	closing   chan struct{}
	ctx       context.Context
	cancel    context.CancelFunc
}

// Open connects to dsn and brings the schema up to date, within openTimeout.
func Open(ctx context.Context, dsn string) (*DB, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("rundb: parse dsn: %w", err)
	}
	cfg.MaxConns = maxConns
	ctx, cancel := context.WithTimeout(ctx, openTimeout)
	defer cancel()
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("rundb: connect: %w", err)
	}
	bg, cancelBG := context.WithCancel(context.Background())
	d := &DB{pool: pool, latest: map[string]uint64{}, closing: make(chan struct{}), ctx: bg, cancel: cancelBG}
	if err := d.migrate(ctx); err != nil {
		cancelBG()
		pool.Close()
		return nil, err
	}
	return d, nil
}

func (d *DB) migrate(ctx context.Context) error {
	tx, err := d.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("rundb: migrate: %w", err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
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

// validKey accepts only what the RunStore writes: one of its file names in a
// run-* directory given as a clean relative path. RestoreMissing writes these
// back to disk, so nothing else may get in.
func validKey(dir, name string) error {
	if dir == "" || dir == "." || path.IsAbs(dir) || path.Clean(dir) != dir ||
		dir == ".." || strings.HasPrefix(dir, "../") || strings.Contains(dir, `\`) ||
		!strings.HasPrefix(path.Base(dir), "run-") {
		return fmt.Errorf("rundb: invalid run dir %q", dir)
	}
	if !isMirrored(name) {
		return fmt.Errorf("rundb: not a run file: %q", name)
	}
	return nil
}

type execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// exec runs one statement under stmtTimeout, cancelled early with ctx.
func exec(ctx context.Context, q execer, sql string, args ...any) (pgconn.CommandTag, error) {
	ctx, cancel := context.WithTimeout(ctx, stmtTimeout)
	defer cancel()
	return q.Exec(ctx, sql, args...)
}

// nextGen allocates a fresh generation number.
func nextGen(ctx context.Context, q interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, stmtTimeout)
	defer cancel()
	var gen int64
	err := q.QueryRow(ctx, `SELECT nextval('run_file_gen')`).Scan(&gen)
	return gen, err
}

// setHead points dir/name at gen and drops every other generation's chunks.
func setHead(ctx context.Context, q execer, dir, name string, gen int64, complete bool) error {
	if _, err := exec(ctx, q, `INSERT INTO run_file_head (dir, name, gen, complete, updated_at) VALUES ($1, $2, $3, $4, now())
		ON CONFLICT (dir, name) DO UPDATE SET gen = excluded.gen, complete = excluded.complete, updated_at = now()`,
		dir, name, gen, complete); err != nil {
		return err
	}
	_, err := exec(ctx, q, `DELETE FROM run_file WHERE dir = $1 AND name = $2 AND gen <> $3`, dir, name, gen)
	return err
}

// putFile writes a new copy of dir/name from r in one transaction; it becomes
// visible only when complete. With ifAbsent it stores nothing and reports
// false when dir/name already has a copy (or another writer is claiming it),
// so the backfill can never overwrite a live copy. stillLatest, when set, is
// asked once the head row is locked; false rolls back with errSuperseded.
func (d *DB) putFile(ctx context.Context, dir, name string, r io.Reader, ifAbsent bool, stillLatest func() bool) (bool, error) {
	if err := validKey(dir, name); err != nil {
		return false, err
	}
	tx, err := d.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("rundb: put %s/%s: %w", dir, name, err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if ifAbsent {
		// Claim dir/name with a placeholder head (gen 0). If a copy exists,
		// or a concurrent transaction holds the claim, this inserts nothing.
		tag, err := exec(ctx, tx, `INSERT INTO run_file_head (dir, name, gen) VALUES ($1, $2, 0) ON CONFLICT (dir, name) DO NOTHING`, dir, name)
		if err != nil {
			return false, fmt.Errorf("rundb: put %s/%s: %w", dir, name, err)
		}
		if tag.RowsAffected() == 0 {
			return false, nil
		}
	}
	gen, err := nextGen(ctx, tx)
	if err != nil {
		return false, fmt.Errorf("rundb: put %s/%s: %w", dir, name, err)
	}
	buf := make([]byte, chunkBytes)
	for seq := 0; ; seq++ {
		n, rerr := io.ReadFull(r, buf)
		// Always store chunk 0, so an empty file exists as one empty row.
		if n > 0 || seq == 0 {
			if _, err := exec(ctx, tx, `INSERT INTO run_file (dir, name, gen, seq, data) VALUES ($1, $2, $3, $4, $5)`,
				dir, name, gen, seq, buf[:n]); err != nil {
				return false, fmt.Errorf("rundb: put %s/%s: %w", dir, name, err)
			}
		}
		if errors.Is(rerr, io.EOF) || errors.Is(rerr, io.ErrUnexpectedEOF) {
			break
		}
		if rerr != nil {
			return false, fmt.Errorf("rundb: put %s/%s: read: %w", dir, name, rerr)
		}
	}
	if err := d.setHeadIfLatest(ctx, tx, dir, name, gen, true, stillLatest); err != nil {
		if errors.Is(err, errSuperseded) {
			return false, err
		}
		return false, fmt.Errorf("rundb: put %s/%s: %w", dir, name, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("rundb: put %s/%s: %w", dir, name, err)
	}
	return true, nil
}

// copyFile streams the current copy of dir/name into w in chunk order.
func (d *DB) copyFile(ctx context.Context, dir, name string, w io.Writer) (bool, error) {
	rows, err := d.pool.Query(ctx, `SELECT f.data FROM run_file_head h
		JOIN run_file f ON f.dir = h.dir AND f.name = h.name AND f.gen = h.gen
		WHERE h.dir = $1 AND h.name = $2 ORDER BY f.seq`, dir, name)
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

// FileKey names one stored file. Complete is false for a stream that was still
// being written, or that the mirror gave up on.
type FileKey struct {
	Dir      string
	Name     string
	Complete bool
}

// List returns every stored file with a current copy, sorted.
func (d *DB) List(ctx context.Context) ([]FileKey, error) {
	rows, err := d.pool.Query(ctx, `SELECT dir, name, complete FROM run_file_head WHERE gen > 0 ORDER BY dir, name`)
	if err != nil {
		return nil, fmt.Errorf("rundb: list: %w", err)
	}
	keys, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (FileKey, error) {
		var k FileKey
		err := row.Scan(&k.Dir, &k.Name, &k.Complete)
		return k, err
	})
	if err != nil {
		return nil, fmt.Errorf("rundb: list: %w", err)
	}
	return keys, nil
}

// logger is the package's slog component tag.
func logger() *slog.Logger { return slog.With("component", "rundb") }
