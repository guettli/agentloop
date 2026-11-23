package rundb

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/guettli/agentloop/internal/runstore"
)

// mirroredFiles are the run-directory files the RunStore writes, and so the
// only ones this package stores.
var mirroredFiles = []string{
	runstore.PromptFile, runstore.ConfigFile, runstore.OutputFile,
	runstore.StderrFile, runstore.SessionSnapshotFile,
}

func isMirrored(name string) bool { return slices.Contains(mirroredFiles, name) }

// RestoredMarker is written into the data directory once its run files were
// restored (or found in place). Its absence is how a leader recognises a
// fresh volume: RestoreMissing restores only then, like Litestream's
// restore -if-db-not-exists, and PruneDeleted refuses to run without it.
const RestoredMarker = ".rundb-restored"

// RestoreMissing restores the stored run files onto a fresh volume: when base
// has no RestoredMarker it writes every stored file that is missing under base
// back to base/<dir>/<name>, then writes the marker. With the marker present it
// does nothing, so pruned runs are not brought back on every start. Present
// files are never overwritten (the volume is the working copy). Each file goes
// to a temp file first and is renamed, so a crash never leaves a truncated
// file; an interrupted restore simply runs again on the next start.
func (d *DB) RestoreMissing(ctx context.Context, base string) (restored, incomplete int, err error) {
	marker := filepath.Join(base, RestoredMarker)
	if _, err := os.Stat(marker); err == nil {
		return 0, 0, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return 0, 0, fmt.Errorf("rundb: restore: %w", err)
	}
	keys, err := d.List(ctx)
	if err != nil {
		return 0, 0, err
	}
	for _, k := range keys {
		if err := ctx.Err(); err != nil {
			return restored, incomplete, err
		}
		if err := validKey(k.Dir, k.Name); err != nil {
			logger().Warn("skipping stored run file with an invalid key", "dir", k.Dir, "name", k.Name, "err", err)
			continue
		}
		target := filepath.Join(base, filepath.FromSlash(k.Dir), k.Name)
		if _, err := os.Lstat(target); err == nil {
			continue
		} else if !errors.Is(err, fs.ErrNotExist) {
			return restored, incomplete, fmt.Errorf("rundb: restore %s/%s: %w", k.Dir, k.Name, err)
		}
		if err := d.restoreFile(ctx, k, target); err != nil {
			return restored, incomplete, err
		}
		restored++
		if !k.Complete {
			// A stream cut off mid-write (the leader died with it) or one the
			// mirror gave up on: still the best copy there is.
			incomplete++
		}
	}
	if err := os.WriteFile(marker, []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o644); err != nil {
		return restored, incomplete, fmt.Errorf("rundb: restore: %w", err)
	}
	return restored, incomplete, nil
}

func (d *DB) restoreFile(ctx context.Context, k FileKey, target string) error {
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return fmt.Errorf("rundb: restore %s/%s: %w", k.Dir, k.Name, err)
	}
	f, err := os.CreateTemp(filepath.Dir(target), "."+k.Name+".restore-*")
	if err != nil {
		return fmt.Errorf("rundb: restore %s/%s: %w", k.Dir, k.Name, err)
	}
	tmp := f.Name()
	defer func() { _ = os.Remove(tmp) }()
	if _, err := d.copyFile(ctx, k.Dir, k.Name, f); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Chmod(0o644); err != nil {
		_ = f.Close()
		return fmt.Errorf("rundb: restore %s/%s: %w", k.Dir, k.Name, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("rundb: restore %s/%s: %w", k.Dir, k.Name, err)
	}
	if err := os.Rename(tmp, target); err != nil {
		return fmt.Errorf("rundb: restore %s/%s: %w", k.Dir, k.Name, err)
	}
	return nil
}

// backfillMarker records in rundb_state that Backfill walked the whole volume.
const backfillMarker = "backfill-v1"

// Backfill copies the run files under base that predate the mirror into the
// database, once: it records a marker when it finished and does nothing on
// later calls. Files changed at or after before (the process start) are
// skipped: those are this process's own writes, which the mirror copies. A
// file that already has a copy is never replaced, so a live copy always wins.
// Files that vanish while it walks (runs pruned meanwhile) are skipped, and an
// interrupted backfill resumes on the next start.
func (d *DB) Backfill(ctx context.Context, base string, before time.Time) (copied int, err error) {
	var done bool
	if err := d.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM rundb_state WHERE key = $1)`, backfillMarker).Scan(&done); err != nil {
		return 0, fmt.Errorf("rundb: backfill: %w", err)
	}
	if done {
		return 0, nil
	}
	walkErr := filepath.WalkDir(base, func(p string, e fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if e.IsDir() || !e.Type().IsRegular() || !isMirrored(e.Name()) {
			return nil
		}
		rel, err := filepath.Rel(base, filepath.Dir(p))
		if err != nil {
			return err
		}
		dir := filepath.ToSlash(rel)
		if validKey(dir, e.Name()) != nil {
			return nil
		}
		info, err := e.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if !info.ModTime().Before(before) {
			return nil
		}
		f, err := os.Open(p)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		stored, err := d.putFile(ctx, dir, e.Name(), f, true, nil)
		if err != nil {
			return err
		}
		if stored {
			copied++
		}
		return nil
	})
	if walkErr != nil {
		return copied, fmt.Errorf("rundb: backfill: %w", walkErr)
	}
	if _, err := d.pool.Exec(ctx, `INSERT INTO rundb_state (key, value) VALUES ($1, $2) ON CONFLICT (key) DO NOTHING`,
		backfillMarker, time.Now().UTC().Format(time.RFC3339)); err != nil {
		return copied, fmt.Errorf("rundb: backfill: %w", err)
	}
	return copied, nil
}

// pruneQuietPeriod keeps a stored dir whose copy changed this recently, even
// if its directory is not on the volume (yet).
const pruneQuietPeriod = time.Hour

// pruneMaxShare and pruneMinRefuse bound one PruneDeleted pass: when more than
// pruneMaxShare of the stored dirs (and at least pruneMinRefuse) are missing
// from the volume, the volume was lost or swapped, not pruned, and deleting
// their copies would destroy exactly what a restore needs.
const (
	pruneMaxShare  = 0.25
	pruneMinRefuse = 50
)

// PruneDeleted drops the stored copies of run directories that are gone from
// base: the leader prunes old runs on disk (meta.PruneRuns and friends), and
// the copy follows so the database does not grow without bound and a later
// restore does not bring them back. It refuses without the RestoredMarker and
// when implausibly many dirs are missing (see pruneMaxShare).
func (d *DB) PruneDeleted(ctx context.Context, base string) (pruned int, err error) {
	if _, err := os.Stat(filepath.Join(base, RestoredMarker)); err != nil {
		return 0, fmt.Errorf("rundb: prune: data dir not restored (%w); refusing", err)
	}
	rows, err := d.pool.Query(ctx, `SELECT dir, max(updated_at) < now() - make_interval(secs => $1) FROM run_file_head GROUP BY dir`,
		pruneQuietPeriod.Seconds())
	if err != nil {
		return 0, fmt.Errorf("rundb: prune: %w", err)
	}
	var all int
	var gone []string
	for rows.Next() {
		var dir string
		var quiet bool
		if err := rows.Scan(&dir, &quiet); err != nil {
			rows.Close()
			return 0, fmt.Errorf("rundb: prune: %w", err)
		}
		all++
		if !quiet || validKey(dir, runstore.PromptFile) != nil {
			continue
		}
		if _, err := os.Stat(filepath.Join(base, filepath.FromSlash(dir))); errors.Is(err, fs.ErrNotExist) {
			gone = append(gone, dir)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("rundb: prune: %w", err)
	}
	if len(gone) >= pruneMinRefuse && float64(len(gone)) > pruneMaxShare*float64(all) {
		return 0, fmt.Errorf("rundb: prune: %d of %d stored run dirs are missing from %s; that looks like a lost volume, not pruning; refusing",
			len(gone), all, base)
	}
	for _, dir := range gone {
		if err := d.dropDir(ctx, dir); err != nil {
			return pruned, err
		}
		pruned++
	}
	return pruned, nil
}

func (d *DB) dropDir(ctx context.Context, dir string) error {
	tx, err := d.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("rundb: prune %s: %w", dir, err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := exec(ctx, tx, `DELETE FROM run_file_head WHERE dir = $1`, dir); err != nil {
		return fmt.Errorf("rundb: prune %s: %w", dir, err)
	}
	if _, err := exec(ctx, tx, `DELETE FROM run_file WHERE dir = $1`, dir); err != nil {
		return fmt.Errorf("rundb: prune %s: %w", dir, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("rundb: prune %s: %w", dir, err)
	}
	return nil
}
