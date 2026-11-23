package main

import (
	"context"
	"testing"

	"github.com/guettli/agentloop/internal/runstore"
)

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

// A configured but unreachable database stops the daemon instead of running on
// without the durable copy.
func TestOpenRunDBUnreachableFails(t *testing.T) {
	_, _, err := openRunDB(context.Background(), "postgres://u:p@127.0.0.1:1/db?sslmode=disable&connect_timeout=2", t.TempDir())
	if err == nil {
		t.Fatal("want an error for an unreachable run database")
	}
}
