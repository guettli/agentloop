package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/guettli/agentloop/internal/configdb"
)

// openWebUIStore moves an old <data>/webui directory into the config DB once
// and serves every later open from the DB (agentloop#1516 C3).
func TestOpenWebUIStoreMigrates(t *testing.T) {
	data := t.TempDir()
	// An old-layout directory, as a pre-C3 binary left it.
	users := filepath.Join(data, webuiStoreDirName, "users")
	if err := os.MkdirAll(users, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(users, "alice.json"), []byte(`{"id":"aA==","name":"alice"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := configdb.Open(filepath.Join(data, "config.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	s, err := openWebUIStore(data, db)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.GetUser("alice"); err != nil || !ok {
		t.Fatalf("user not migrated: %v %v", ok, err)
	}
	if _, err := os.Stat(filepath.Join(data, webuiStoreDirName)); !os.IsNotExist(err) {
		t.Fatalf("old dir still in place: %v", err)
	}
	if err := s.Ping(); err != nil {
		t.Fatal(err)
	}

	s2, err := openWebUIStore(data, db)
	if err != nil {
		t.Fatal(err)
	}
	if us, _ := s2.ListUsers(); len(us) != 1 {
		t.Fatalf("reopen: users = %v", us)
	}
}
