package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/configdb"
	"github.com/guettli/agentloop/internal/webui/store"
)

// runPasskey drives the passkey command the way main() does, without
// constructing the full root command tree.
func runPasskey(args []string) error {
	cmd := newPasskeyCmd()
	cmd.SetArgs(args)
	return cmd.Execute()
}

func newPasskeyStore(t *testing.T) (*store.Store, string) {
	t.Helper()
	dataDir := t.TempDir()
	db, err := configdb.Open(filepath.Join(dataDir, "config.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	s, err := openWebUIStore(dataDir, db)
	if err != nil {
		t.Fatal(err)
	}
	return s, dataDir
}

func TestPasskeyListEmpty(t *testing.T) {
	s, _ := newPasskeyStore(t)
	var buf bytes.Buffer
	if err := passkeyList(&buf, s); err != nil {
		t.Fatalf("passkeyList: %v", err)
	}
	out := buf.String()
	for _, want := range []string{"Pending registrations (0)", "Approved users (0)", "(none)"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in output:\n%s", want, out)
		}
	}
}

func TestPasskeyApprovePending(t *testing.T) {
	s, _ := newPasskeyStore(t)
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	id, _ := store.NewUserHandle()
	if err := s.SavePending(&store.Pending{
		User:      store.User{ID: id, Name: "alice", DisplayName: "Alice", CreatedAt: now},
		CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := passkeyApprove(&buf, s, "alice"); err != nil {
		t.Fatalf("passkeyApprove: %v", err)
	}
	if !strings.Contains(buf.String(), "approved alice") {
		t.Fatalf("approve output: %q", buf.String())
	}
	if _, ok, _ := s.GetUser("alice"); !ok {
		t.Fatal("user not present after approve")
	}
	if _, ok, _ := s.GetPending("alice"); ok {
		t.Fatal("pending still present after approve")
	}
}

func TestPasskeyApproveMissing(t *testing.T) {
	s, _ := newPasskeyStore(t)
	var buf bytes.Buffer
	err := passkeyApprove(&buf, s, "ghost")
	if err == nil || !strings.Contains(err.Error(), "no pending") {
		t.Fatalf("approve missing: err=%v", err)
	}
}

func TestPasskeyRejectAndDelete(t *testing.T) {
	s, _ := newPasskeyStore(t)
	now := time.Now().UTC()
	id, _ := store.NewUserHandle()
	if err := s.SavePending(&store.Pending{
		User:      store.User{ID: id, Name: "eve", DisplayName: "Eve", CreatedAt: now},
		CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := passkeyReject(&buf, s, "eve"); err != nil {
		t.Fatalf("reject: %v", err)
	}
	if _, ok, _ := s.GetPending("eve"); ok {
		t.Fatal("pending still present after reject")
	}

	// Delete needs an approved user. Create one directly.
	if err := s.SaveUser(&store.User{ID: id, Name: "carol", DisplayName: "Carol", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	buf.Reset()
	if err := passkeyDelete(&buf, s, "carol"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, ok, _ := s.GetUser("carol"); ok {
		t.Fatal("user still present after delete")
	}
	if err := passkeyDelete(&buf, s, "carol"); err == nil {
		t.Fatal("delete missing must error")
	}
}

func TestRunPasskeyUsage(t *testing.T) {
	if err := runPasskey(nil); err == nil {
		t.Fatal("runPasskey() with no args should error")
	}
	if err := runPasskey([]string{"bogus-subcommand"}); err == nil {
		t.Fatal("runPasskey(bogus) should error")
	}
}
