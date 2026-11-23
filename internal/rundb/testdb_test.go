package rundb

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"os"
	"testing"

	"github.com/jackc/pgx/v5"
)

// testDSNEnv points the tests at a Postgres server whose user may create
// databases. CI starts one as a Dagger service (.dagger/main.go); locally run
// any Postgres and export it, e.g.
// postgres://postgres:pw@localhost:5432/postgres?sslmode=disable.
const testDSNEnv = "AGENTLOOP_TEST_PG_DSN"

// newTestDB opens a DB on a fresh, empty database that is dropped when the
// test ends. Without a server the test is skipped, unless AGENTLOOP_REQUIRE_PG
// is set (CI sets it), so the suite cannot pass there by silently skipping.
func newTestDB(t *testing.T) (*DB, string) {
	t.Helper()
	admin := os.Getenv(testDSNEnv)
	if admin == "" {
		if os.Getenv("AGENTLOOP_REQUIRE_PG") != "" {
			t.Fatalf("%s is not set but AGENTLOOP_REQUIRE_PG is; the rundb tests need a Postgres server", testDSNEnv)
		}
		t.Skipf("%s not set; skipping tests that need Postgres", testDSNEnv)
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, admin)
	if err != nil {
		t.Fatalf("connect %s: %v", testDSNEnv, err)
	}
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	name := "rundb_test_" + hex.EncodeToString(b)
	if _, err := conn.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatalf("create database: %v", err)
	}
	u, err := url.Parse(admin)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	dsn := u.String()
	d, err := Open(ctx, dsn)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() {
		d.Close()
		_, _ = conn.Exec(ctx, "DROP DATABASE "+name+" WITH (FORCE)")
		_ = conn.Close(ctx)
	})
	return d, dsn
}

// readFile returns the stored copy of dir/name, or ok=false when there is none.
func (d *DB) readFile(t *testing.T, dir, name string) ([]byte, bool) {
	t.Helper()
	var out bytes.Buffer
	ok, err := d.copyFile(context.Background(), dir, name, &out)
	if err != nil {
		t.Fatalf("read %s/%s: %v", dir, name, err)
	}
	return out.Bytes(), ok
}

// complete reports the head's complete flag of dir/name.
func (d *DB) complete(t *testing.T, dir, name string) bool {
	t.Helper()
	var c bool
	if err := d.pool.QueryRow(context.Background(), `SELECT complete FROM run_file_head WHERE dir = $1 AND name = $2`, dir, name).Scan(&c); err != nil {
		t.Fatalf("head %s/%s: %v", dir, name, err)
	}
	return c
}

// wait blocks until the stream is stored or given up.
func (w *streamWriter) wait() { <-w.done }

// waitPending waits for every background copy to finish.
func (d *DB) waitPending() { d.wg.Wait() }
