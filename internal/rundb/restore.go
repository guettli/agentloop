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
// only ones this package stores.
var mirroredFiles = []string{
	runstore.PromptFile, runstore.ConfigFile, runstore.OutputFile,
	runstore.StderrFile, runstore.SessionSnapshotFile, runstore.ModelUsageFile,
}

func isMirrored(name string) bool { return slices.Contains(mirroredFiles, name) }

// RestoredMarker is written into the data directory once its run files were
// restored (or found in place). Its absence is how a leader recognises a
// fresh volume: RestoreMissing restores only then, like Litestream's
// restore -if-db-not-exists, and PruneDeleted refuses to run without it.
const RestoredMarker = ".rundb-restored"

// RestoringMarker exists while RestoreMissing runs. A volume carrying it is
// still fresh: its run trees are a partial restore, not a volume in use.
const RestoringMarker = ".rundb-restoring"

// UnmirroredMarker is written into the data directory when the daemon starts
// without the run database (it was unreachable): what that process writes
// stays on the volume only. The next Backfill then runs again, even after its
// one-time pass, and removes the marker when done.
const UnmirroredMarker = ".rundb-unmirrored"

// MarkUnmirrored writes UnmirroredMarker into base, keeping an existing one
// (its time is when mirroring stopped first).
func MarkUnmirrored(base string) error {
	f, err := os.OpenFile(filepath.Join(base, UnmirroredMarker), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if errors.Is(err, fs.ErrExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := f.WriteString(time.Now().UTC().Format(time.RFC3339) + "\n"); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// HasRunTrees reports whether base already holds loop run trees
// (<loop>/issues or <loop>/chat-runs): a volume in use, even if it predates
// the RestoredMarker. Only a volume without them is fresh.
func HasRunTrees(base string) (bool, error) {
	for _, pattern := range []string{"*/issues", "*/" + runstore.ChatRunsDirName} {
		m, err := filepath.Glob(filepath.Join(base, pattern))
		if err != nil {
			return false, err
		}
		if len(m) > 0 {
			return true, nil
		}
	}
	return false, nil
}

// RestoreMissing restores the stored run files onto a fresh volume: when base
// has no RestoredMarker it writes every stored file that is missing under base
// back to base/<dir>/<name>, then writes the marker. With the marker present it
// does nothing, so pruned runs are not brought back on every start. Present
// files are never overwritten (the volume is the working copy). Each file goes
// to a temp file first and is renamed, so a crash never leaves a truncated
// file; an interrupted restore simply runs again on the next start.
func (d *DB) RestoreMissing(ctx context.Context, base string) (restored, incomplete int, err error) {
	marker := filepath.Join(base, RestoredMarker)
	restoring := filepath.Join(base, RestoringMarker)
	if _, err := os.Stat(marker); err == nil {
		// Done; a crash between the two markers may have left this one.
		if err := os.Remove(restoring); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return 0, 0, fmt.Errorf("rundb: restore: %w", err)
		}
		return 0, 0, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return 0, 0, fmt.Errorf("rundb: restore: %w", err)
	}
	if err := os.WriteFile(restoring, []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o644); err != nil {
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
	if err := os.Remove(restoring); err != nil {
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
// later calls, unless the volume carries UnmirroredMarker (a process ran
// without the database), which it removes once it caught up. Files changed at or after before (the process start) are
// skipped: those are this process's own writes, which the mirror copies. A
// file that already has a copy is never replaced, so a live copy always wins.
// Files that vanish while it walks (runs pruned meanwhile) are skipped, and an
// interrupted backfill resumes on the next start.
func (d *DB) Backfill(ctx context.Context, base string, before time.Time) (copied int, err error) {
	var done bool
	if err := d.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM rundb_state WHERE key = $1)`, backfillMarker).Scan(&done); err != nil {
		return 0, fmt.Errorf("rundb: backfill: %w", err)
	}
	unmirrored := filepath.Join(base, UnmirroredMarker)
	_, statErr := os.Stat(unmirrored)
	catchUp := statErr == nil
	if done && !catchUp {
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
		// Normally only fill gaps. Catching up after a start without the
		// database, a copy older than the file (a snapshot rewritten
		// meanwhile) is replaced too.
		ifAbsent := true
		if catchUp {
			newer, err := d.fileNewerThanCopy(ctx, dir, e.Name(), info.ModTime())
			if err != nil {
				return err
			}
			ifAbsent = !newer
		}
		// Replacing: once the head row is locked, the file must still be the
		// one read, untouched since before the process start; a live writer
		// that got there first changed it, and then it wins.
		var unchanged func() bool
		if !ifAbsent {
			unchanged = func() bool {
				st, err := os.Stat(p)
				return err == nil && st.ModTime().Equal(info.ModTime()) && st.Size() == info.Size() && st.ModTime().Before(before)
			}
		}
		stored, err := d.putFile(ctx, dir, e.Name(), f, ifAbsent, unchanged)
		if errors.Is(err, errSuperseded) {
			return nil
		}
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
	if catchUp {
		if err := os.Remove(unmirrored); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return copied, fmt.Errorf("rundb: backfill: %w", err)
		}
	}
	return copied, nil
}

// fileNewerThanCopy reports whether dir/name has a copy older than mtime.
func (d *DB) fileNewerThanCopy(ctx context.Context, dir, name string, mtime time.Time) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, stmtTimeout)
	defer cancel()
	var newer bool
	err := d.pool.QueryRow(ctx, `SELECT coalesce(bool_or(updated_at < $3), false) FROM run_file_head
		WHERE dir = $1 AND name = $2 AND gen > 0`, dir, name, mtime).Scan(&newer)
	if err != nil {
		return false, fmt.Errorf("rundb: backfill %s/%s: %w", dir, name, err)
	}
	return newer, nil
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
	var gone, loopGone []string
	loops, loopsGone := map[string]bool{}, map[string]bool{}
	for rows.Next() {
		var dir string
		var quiet bool
		if err := rows.Scan(&dir, &quiet); err != nil {
			rows.Close()
			return 0, fmt.Errorf("rundb: prune: %w", err)
		}
		all++
		if loop, _, _ := strings.Cut(dir, "/"); loop != "" {
			loops[loop] = true
		}
		if !quiet || validKey(dir, runstore.PromptFile) != nil {
			continue
		}
		if _, err := os.Stat(filepath.Join(base, filepath.FromSlash(dir))); !errors.Is(err, fs.ErrNotExist) {
			continue
		}
		// A whole loop tree removed (a repo taken out of AgentLoop) is
		// deliberate and does not count toward the lost-volume guard.
		loop, _, _ := strings.Cut(dir, "/")
		if _, err := os.Stat(filepath.Join(base, loop)); errors.Is(err, fs.ErrNotExist) {
			loopGone = append(loopGone, dir)
			loopsGone[loop] = true
			continue
		}
		gone = append(gone, dir)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("rundb: prune: %w", err)
	}
	if len(gone) >= pruneMinRefuse && float64(len(gone)) > pruneMaxShare*float64(all) {
		return 0, fmt.Errorf("rundb: prune: %d of %d stored run dirs are missing from %s; that looks like a lost volume, not pruning; refusing",
			len(gone), all, base)
	}
	// One loop removed is a repo taken out of AgentLoop; all of them, or
	// several making up half, is a wiped volume (whose marker survived,
	// e.g. rm -rf /data/* skips dotfiles).
	// Then only the per-loop drops are held back (logged each pass until
	// someone looks); pruning inside the loops that remain goes on.
	if lg, la := len(loopsGone), len(loops); lg > 0 && (lg == la || (lg > 1 && 2*lg >= la)) {
		logger().Error("not dropping the copies of missing loop trees: that many missing looks like a wiped volume",
			"loops_missing", lg, "loops_stored", la, "base", base)
		loopGone = nil
	}
	for _, dir := range append(gone, loopGone...) {
		if err := d.dropDir(ctx, dir); err != nil {
			return pruned, err
		}
		pruned++
	}
	// Chunks of generations that are no head (a stale writer's last flush
	// that raced a newer copy) are never read; drop them. Best effort: a
	// failure here must not stop pruning.
	if _, err := exec(ctx, d.pool, `DELETE FROM run_file f WHERE NOT EXISTS (
		SELECT 1 FROM run_file_head h WHERE h.dir = f.dir AND h.name = f.name AND h.gen = f.gen)`); err != nil {
		logger().Warn("dropping orphaned chunks failed", "err", err)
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
