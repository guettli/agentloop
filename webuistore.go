package main

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"time"

	"github.com/guettli/agentloop/internal/configdb"
	"github.com/guettli/agentloop/internal/webui/store"
)

// configDBWebUI is the Web UI store's Backend on the config DB (table
// webui_object), so users, passkeys, sessions and tokens are replicated by
// Litestream together with the repo config (agentloop#1516 C3).
type configDBWebUI struct{ db *configdb.Store }

func (c configDBWebUI) Get(kind, key string) ([]byte, bool, error) { return c.db.WebUIGet(kind, key) }
func (c configDBWebUI) Put(kind, key string, data []byte) error {
	return c.db.WebUIPut(kind, key, data)
}
func (c configDBWebUI) Delete(kind, key string) (bool, error) { return c.db.WebUIDelete(kind, key) }

func (c configDBWebUI) List(kind string) ([]store.Object, error) {
	rows, err := c.db.WebUIList(kind)
	if err != nil {
		return nil, err
	}
	out := make([]store.Object, len(rows))
	for i, r := range rows {
		out[i] = store.Object{Key: r.Key, Data: r.Data}
	}
	return out, nil
}

func (c configDBWebUI) Ping() error {
	_, err := c.db.SchemaVersion()
	return err
}

// openWebUIStore returns the Web UI store on the config DB. A directory-layout
// store left by an older binary (<data>/webui) is imported first and then kept
// as <data>/webui.migrated-<stamp>; see store.MigrateDir.
func openWebUIStore(dataDir string, db *configdb.Store, opts ...store.Option) (*store.Store, error) {
	b := configDBWebUI{db: db}
	dir := filepath.Join(dataDir, webuiStoreDirName)
	n, err := store.MigrateDir(dir, b, time.Now().UTC().Format("20060102T150405Z"))
	if err != nil {
		return nil, fmt.Errorf("move the Web UI store %s into the config DB: %w", dir, err)
	}
	if n > 0 {
		slog.Info("moved the Web UI store into the config DB; the old directory is kept as a backup",
			"component", "webui", "records", n, "dir", dir+".migrated-*")
	}
	return store.NewWithBackend(b, opts...), nil
}

// runWebUICleanup deletes expired sessions and WebAuthn challenges hourly
// until ctx ends. Reads already ignore expired records; this keeps them from
// piling up in the (replicated) config DB.
func runWebUICleanup(ctx context.Context, s *store.Store) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		if err := s.CleanupExpired(time.Now()); err != nil {
			slog.Warn("clean up expired Web UI sessions", "component", "webui", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
