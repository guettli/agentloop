package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/guettli/agentloop/internal/rundb"
	"github.com/guettli/agentloop/internal/runstore"
)

const unreachableDSN = "postgres://u:p@127.0.0.1:1/db?sslmode=disable&connect_timeout=2"

func TestOpenRunDBWithoutDSNUsesPlainFS(t *testing.T) {
	rs, closeFn, err := openRunDB(context.Background(), "", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer closeFn()
	if _, ok := rs.(runstore.FS); !ok {
		t.Fatalf("got %T, want runstore.FS", rs)
	}
}

// On a fresh volume the restore is the point: an unreachable database stops
// the daemon.
func TestOpenRunDBUnreachableOnFreshVolumeFails(t *testing.T) {
	if _, _, err := openRunDB(context.Background(), unreachableDSN, t.TempDir()); err == nil {
		t.Fatal("want an error for an unreachable run database on a fresh volume")
	}
}

// On a volume that holds its run files, a database outage must not keep the
// daemon from starting.
func TestOpenRunDBUnreachableOnRestoredVolumeStartsWithoutCopy(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, rundb.RestoredMarker), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	rs, closeFn, err := openRunDB(context.Background(), unreachableDSN, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer closeFn()
	if _, ok := rs.(runstore.FS); !ok {
		t.Fatalf("got %T, want runstore.FS", rs)
	}
}

// A volume in use from before the run database (run trees, no marker yet) is
// not fresh: the first rollout must not depend on Postgres being up.
func TestOpenRunDBUnreachableOnVolumeInUseStartsWithoutCopy(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "loop", "issues", "7.meta"), 0o755); err != nil {
		t.Fatal(err)
	}
	rs, closeFn, err := openRunDB(context.Background(), unreachableDSN, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer closeFn()
	if _, ok := rs.(runstore.FS); !ok {
		t.Fatalf("got %T, want runstore.FS", rs)
	}
	if _, err := os.Stat(filepath.Join(dir, rundb.UnmirroredMarker)); err != nil {
		t.Fatalf("the volume must be marked unmirrored: %v", err)
	}
}

// A restore that did not finish leaves run trees, but the volume is still
// fresh: an unreachable database must stop the daemon, not start it on a
// partial volume.
func TestOpenRunDBUnreachableDuringInterruptedRestoreFails(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "loop", "issues", "7.meta"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, rundb.RestoringMarker), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := openRunDB(context.Background(), unreachableDSN, dir); err == nil {
		t.Fatal("want an error while a restore is unfinished")
	}
}
