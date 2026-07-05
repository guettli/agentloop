package webui

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/configdb"
)

// storeFromDir opens a fresh configdb store and imports every loop/*/ subtree
// from dir into it. Used by tests that predate the v2 cutover (issue #687) and
// build their fixture as a loop directory on disk; the helper lets them keep
// that setup while still handing NewData the *configdb.Store it now expects.
//
// An empty or malformed dir returns an open store with zero repos so the
// caller's assertions surface the underlying test error rather than a helper
// panic.
func storeFromDir(t *testing.T, dir string) *configdb.Store {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "config.db")
	store, err := configdb.Open(dbPath)
	if err != nil {
		t.Fatalf("storeFromDir: open configdb: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	matches, err := filepath.Glob(filepath.Join(dir, "*", "config.yaml"))
	if err != nil {
		t.Fatalf("storeFromDir: scan %s: %v", dir, err)
	}
	ctx := context.Background()
	for _, m := range matches {
		configDir := filepath.Dir(m)
		repo, err := config.LoadRepo(configDir)
		if err != nil {
			t.Fatalf("storeFromDir: LoadRepo %s: %v", configDir, err)
		}
		if err := store.UpsertRepo(ctx, repo); err != nil {
			t.Fatalf("storeFromDir: UpsertRepo %s: %v", repo.Name, err)
		}
	}
	return store
}
