package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/guettli/agentloop/internal/rundb"
	"github.com/guettli/agentloop/internal/runstore"
)

// runDBDSNEnv names the Postgres DSN of the run database (agentloop#1516 C2).
// In the cluster it is the uri of the CloudNativePG app secret.
const runDBDSNEnv = "AGENTLOOP_PG_DSN"

// runDBPruneInterval is how often the stored copies of pruned run dirs are
// dropped.
const runDBPruneInterval = time.Hour

// openRunDB returns the RunStore the leader writes run files through. With no
// dsn that is the plain FS. Otherwise it opens the run database, restores the
// run files onto a fresh volume, and returns a Mirrored store; in the
// background it backfills the files that predate the database (once) and
// drops the copies of pruned run dirs (hourly). The returned func stops that
// and closes the database.
//
// An unreachable database is fatal only on a fresh volume (freshVolume), where
// the restore is the point. On a volume in use the daemon starts without the
// copy, says so at error level and marks the volume, so the next start with
// the database backfills what this process wrote: a database outage must not
// keep the whole fleet from restarting.
func openRunDB(ctx context.Context, dsn, dataDir string) (runstore.RunStore, func(), error) {
	if dsn == "" {
		slog.Info("no run database configured; run files live on the data volume only",
			"component", "rundb", "env", runDBDSNEnv)
		return runstore.FS{}, func() {}, nil
	}
	start := time.Now()
	db, err := rundb.Open(ctx, dsn)
	if err != nil {
		fresh, freshErr := freshVolume(dataDir)
		if freshErr != nil {
			return nil, nil, fmt.Errorf("daemon: run database: %w (and checking the data volume: %w)", err, freshErr)
		}
		if fresh {
			return nil, nil, fmt.Errorf("daemon: run database (needed to restore the run files onto this fresh volume): %w", err)
		}
		// The next start with the database copies what this process writes.
		if markErr := rundb.MarkUnmirrored(dataDir); markErr != nil {
			return nil, nil, fmt.Errorf("daemon: run database: %w (and marking the volume unmirrored: %w)", err, markErr)
		}
		slog.Error("run database unreachable; starting WITHOUT the durable copy of run files, only the volume has them until the next start with the database",
			"component", "rundb", "err", err)
		return runstore.FS{}, func() {}, nil
	}
	restored, incomplete, err := db.RestoreMissing(ctx, dataDir)
	if err != nil {
		db.Close()
		return nil, nil, fmt.Errorf("daemon: restore run files: %w", err)
	}
	slog.Info("run database ready", "component", "rundb",
		"restored_files", restored, "restored_incomplete", incomplete, "startup_ms", time.Since(start).Milliseconds())

	bctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	done := make(chan struct{})
	go func() {
		defer close(done)
		runDBMaintenance(bctx, db, dataDir, start)
	}()
	return runstore.NewMirrored(dataDir, db), func() {
		cancel()
		<-done
		db.Close()
		if db.MissedWrites() {
			if err := rundb.MarkUnmirrored(dataDir); err != nil {
				slog.Error("run files written during shutdown were not copied and the volume could not be marked for catch-up",
					"component", "rundb", "err", err)
			}
		}
	}, nil
}

// freshVolume reports whether dataDir is a fresh volume: no RestoredMarker and
// no loop run trees. A volume in use from before the run database (no marker
// yet, but run trees) is not fresh.
func freshVolume(dataDir string) (bool, error) {
	// A restore that did not finish leaves run trees: still fresh.
	if _, err := os.Stat(filepath.Join(dataDir, rundb.RestoringMarker)); err == nil {
		return true, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	if _, err := os.Stat(filepath.Join(dataDir, rundb.RestoredMarker)); err == nil {
		return false, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	trees, err := rundb.HasRunTrees(dataDir)
	return !trees, err
}

// runDBMaintenance backfills once, then prunes every runDBPruneInterval until
// ctx ends.
func runDBMaintenance(ctx context.Context, db *rundb.DB, dataDir string, processStart time.Time) {
	begin := time.Now()
	copied, err := db.Backfill(ctx, dataDir, processStart)
	switch {
	case err != nil && ctx.Err() == nil:
		slog.Error("backfill of older run files into the run database stopped; it resumes on the next start",
			"component", "rundb", "copied_files", copied, "err", err)
	case copied > 0:
		slog.Info("backfilled older run files into the run database", "component", "rundb",
			"copied_files", copied, "duration_s", int(time.Since(begin).Seconds()))
	}
	ticker := time.NewTicker(runDBPruneInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		pruned, err := db.PruneDeleted(ctx, dataDir)
		if err != nil {
			if ctx.Err() == nil {
				slog.Error("pruning the run database failed", "component", "rundb", "err", err)
			}
			continue
		}
		if pruned > 0 {
			slog.Info("dropped stored copies of pruned run dirs", "component", "rundb", "dirs", pruned)
		}
	}
}
