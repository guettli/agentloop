package forgemirror

import (
	"testing"
	"time"
)

func TestCIStatusCacheTerminalVsPending(t *testing.T) {
	m, clock := testMirror(t)

	// Pending is never served from cache.
	if err := m.SetCIStatus("sha-p", "main", CIStatusPending); err != nil {
		t.Fatalf("SetCIStatus pending: %v", err)
	}
	if _, ok := m.FreshCIStatus("sha-p", time.Minute); ok {
		t.Fatal("pending verdict must not be served from cache")
	}

	// A fresh terminal verdict is served.
	if err := m.SetCIStatus("sha-s", "main", CIStatusSuccess); err != nil {
		t.Fatalf("SetCIStatus success: %v", err)
	}
	if st, ok := m.FreshCIStatus("sha-s", time.Minute); !ok || st != CIStatusSuccess {
		t.Fatalf("fresh terminal verdict not served: %q ok=%v", st, ok)
	}

	// Past the TTL it is treated as stale.
	*clock = (*clock).Add(2 * time.Minute)
	if _, ok := m.FreshCIStatus("sha-s", time.Minute); ok {
		t.Fatal("stale verdict served past TTL")
	}

	// Missing SHA -> not ok.
	if _, ok := m.FreshCIStatus("nope", time.Minute); ok {
		t.Fatal("missing verdict reported present")
	}
}

func TestSchemaV2MigratesCITable(t *testing.T) {
	m, _ := testMirror(t)
	v, err := m.SchemaVersion()
	if err != nil {
		t.Fatalf("SchemaVersion: %v", err)
	}
	if v != currentSchemaVersion {
		t.Fatalf("schema version = %d, want %d", v, currentSchemaVersion)
	}
	var name string
	if err := m.db.QueryRow(`SELECT name FROM sqlite_master WHERE type='table' AND name='ci_status'`).Scan(&name); err != nil {
		t.Fatalf("ci_status table missing: %v", err)
	}
}
