package rundb

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/guettli/agentloop/internal/runstore"
)

// mirroredFiles are the run-directory files the RunStore writes, and so the
// ones Backfill copies.
var mirroredFiles = []string{
	runstore.PromptFile, runstore.ConfigFile, runstore.OutputFile,
	runstore.StderrFile, runstore.SessionSnapshotFile,
}

func isMirrored(name string) bool { return slices.Contains(mirroredFiles, name) }

// RestoreMissing writes every stored file that is missing under base back to
// base/<dir>/<name>, and leaves present files alone: the volume is the working
// copy, and a file on it may be newer than the stored one (a stream still being
// written). It is what lets a leader on an empty volume continue with all run
// data. Each file is written to a temp file and renamed, so a crash never
// leaves a truncated file that a later RestoreMissing would skip.
func (d *DB) RestoreMissing(ctx context.Context, base string) (restored int, err error) {
	keys, err := d.List(ctx)
	if err != nil {
		return 0, err
	}
	for _, k := range keys {
		if err := ctx.Err(); err != nil {
			return restored, err
		}
		if err := validKey(k.Dir, k.Name); err != nil {
			logger().Warn("skipping stored run file with an invalid key", "dir", k.Dir, "name", k.Name, "err", err)
			continue
		}
		target := filepath.Join(base, filepath.FromSlash(k.Dir), k.Name)
		if _, err := os.Lstat(target); err == nil {
			continue
		} else if !errors.Is(err, fs.ErrNotExist) {
			return restored, fmt.Errorf("rundb: restore %s/%s: %w", k.Dir, k.Name, err)
		}
		if err := d.restoreFile(ctx, k, target); err != nil {
			return restored, err
		}
		restored++
	}
	return restored, nil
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

// backfillQuietPeriod skips files changed this recently: such a file may be a
// stream whose writer is mirroring it right now, and storing a second copy
// from disk would race that writer.
const backfillQuietPeriod = time.Hour

// Backfill copies the mirrored files that predate the mirror (written before
// this database existed) from base into the database, once: it records a
// marker when it finished and does nothing on later calls. Files already
// stored are skipped, so an interrupted backfill resumes where it stopped.
func (d *DB) Backfill(ctx context.Context, base string) (copied int, err error) {
	var done bool
	if err := d.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM rundb_state WHERE key = $1)`, backfillMarker).Scan(&done); err != nil {
		return 0, fmt.Errorf("rundb: backfill: %w", err)
	}
	if done {
		return 0, nil
	}
	cutoff := time.Now().Add(-backfillQuietPeriod)
	walkErr := filepath.WalkDir(base, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if e.IsDir() || !e.Type().IsRegular() || !isMirrored(e.Name()) {
			return nil
		}
		parent := filepath.Dir(p)
		if !strings.HasPrefix(filepath.Base(parent), "run-") {
			return nil
		}
		rel, err := filepath.Rel(base, parent)
		if err != nil {
			return err
		}
		dir := filepath.ToSlash(rel)
		if validKey(dir, e.Name()) != nil {
			return nil
		}
		info, err := e.Info()
		if err != nil {
			return err
		}
		if info.ModTime().After(cutoff) {
			return nil
		}
		stored, err := d.has(ctx, dir, e.Name())
		if err != nil {
			return err
		}
		if stored {
			return nil
		}
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		if err := d.PutFile(dir, e.Name(), f); err != nil {
			return err
		}
		copied++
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
