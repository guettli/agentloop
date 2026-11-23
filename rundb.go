package main

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/guettli/agentloop/internal/rundb"
	"github.com/guettli/agentloop/internal/runstore"
)

// runDBDSNEnv names the Postgres DSN of the run database (agentloop#1516 C2).
// In the cluster it is the uri of the CloudNativePG app secret.
const runDBDSNEnv = "AGENTLOOP_PG_DSN"

// openRunDB returns the RunStore the leader writes run files through. With no
// dsn that is the plain FS. Otherwise it opens the run database, restores the
// run files missing under dataDir from it, starts the one-time backfill of the
// files that predate it in the background, and returns a Mirrored store. The
// returned func closes the database.
//
// A configured database that cannot be opened is a startup failure: running on
// silently without the durable copy is what this is here to prevent.
func openRunDB(ctx context.Context, dsn, dataDir string) (runstore.RunStore, func(), error) {
	if dsn == "" {
		slog.Info("no run database configured; run files live on the data volume only",
			"component", "rundb", "env", runDBDSNEnv)
		return runstore.FS{}, func() {}, nil
	}
	db, err := rundb.Open(ctx, dsn)
	if err != nil {
		return nil, nil, fmt.Errorf("daemon: run database: %w", err)
	}
	start := time.Now()
	restored, err := db.RestoreMissing(ctx, dataDir)
	if err != nil {
		db.Close()
		return nil, nil, fmt.Errorf("daemon: restore run files: %w", err)
	}
	slog.Info("run database ready", "component", "rundb",
		"restored_files", restored, "restore_ms", time.Since(start).Milliseconds())

	bctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	done := make(chan struct{})
	go func() {
		defer close(done)
		start := time.Now()
		copied, err := db.Backfill(bctx, dataDir)
		if err != nil {
			slog.Error("backfill of older run files into the run database stopped; it resumes on the next start",
				"component", "rundb", "copied_files", copied, "err", err)
			return
		}
		if copied > 0 {
			slog.Info("backfilled older run files into the run database", "component", "rundb",
				"copied_files", copied, "duration_s", int(time.Since(start).Seconds()))
		}
	}()
	return runstore.NewMirrored(dataDir, db), func() {
		cancel()
		<-done
		db.Close()
	}, nil
}
