package store

import (
	"bytes"
	"errors"
	"io/fs"
	"strings"
	"testing"
	"time"

	"github.com/go-webauthn/webauthn/webauthn"
)

func TestValidateUsername(t *testing.T) {
	good := []string{"alice", "Alice123", "a.b-c_d", "x"}
	for _, n := range good {
		if err := ValidateUsername(n); err != nil {
			t.Errorf("ValidateUsername(%q) unexpected error: %v", n, err)
		}
	}
	bad := []string{"", "with space", "../etc/passwd", "ä", strings.Repeat("x", 65)}
	for _, n := range bad {
		if err := ValidateUsername(n); err == nil {
			t.Errorf("ValidateUsername(%q): expected error", n)
		}
	}
}

func TestSavePendingAndApprove(t *testing.T) {
	s := New(t.TempDir())
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	id, err := NewUserHandle()
	if err != nil {
		t.Fatal(err)
	}
	p := &Pending{
		User: User{
			ID:          id,
			Name:        "alice",
			DisplayName: "Alice",
			Credentials: []webauthn.Credential{{ID: []byte("cred-1")}},
			CreatedAt:   now,
		},
		CreatedAt:  now,
		RemoteAddr: "192.0.2.1:1234",
	}
	if err := s.SavePending(p); err != nil {
		t.Fatalf("SavePending: %v", err)
	}

	got, ok, err := s.GetPending("alice")
	if err != nil || !ok {
		t.Fatalf("GetPending: ok=%v err=%v", ok, err)
	}
	if got.RemoteAddr != "192.0.2.1:1234" || got.User.Name != "alice" {
		t.Fatalf("GetPending returned %+v", got)
	}

	pending, err := s.ListPending()
	if err != nil || len(pending) != 1 {
		t.Fatalf("ListPending: len=%d err=%v", len(pending), err)
	}

	user, err := s.Approve("alice")
	if err != nil {
		t.Fatalf("Approve: %v", err)
	}
	if !bytes.Equal(user.ID, id) {
		t.Fatalf("Approve returned mismatched user")
	}

	if _, ok, _ := s.GetPending("alice"); ok {
		t.Fatal("pending entry should be gone after Approve")
	}
	if _, ok, err := s.GetUser("alice"); err != nil || !ok {
		t.Fatalf("GetUser after approval: ok=%v err=%v", ok, err)
	}

	// Approving a non-existent pending registration must return ErrNotExist.
	if _, err := s.Approve("nobody"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Approve(missing): want fs.ErrNotExist, got %v", err)
	}
}

func TestSavePendingRejectsExistingUser(t *testing.T) {
	s := New(t.TempDir())
	now := time.Now().UTC()
	id, _ := NewUserHandle()
	u := &User{ID: id, Name: "bob", DisplayName: "Bob", CreatedAt: now}
	if err := s.SaveUser(u); err != nil {
		t.Fatal(err)
	}
	p := &Pending{User: *u, CreatedAt: now}
	if err := s.SavePending(p); err == nil {
		t.Fatal("SavePending must refuse to overwrite an existing user")
	}
}

func TestGetUserByHandle(t *testing.T) {
	s := New(t.TempDir())
	now := time.Now().UTC()
	id, _ := NewUserHandle()
	if err := s.SaveUser(&User{ID: id, Name: "carol", DisplayName: "Carol", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	other, _ := NewUserHandle()
	if err := s.SaveUser(&User{ID: other, Name: "dave", DisplayName: "Dave", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetUserByHandle(id)
	if err != nil {
		t.Fatalf("GetUserByHandle: %v", err)
	}
	if got.Name != "carol" {
		t.Fatalf("GetUserByHandle: want carol, got %q", got.Name)
	}
	if _, err := s.GetUserByHandle([]byte("nope")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("GetUserByHandle(missing): want fs.ErrNotExist, got %v", err)
	}
}

func TestRejectPending(t *testing.T) {
	s := New(t.TempDir())
	now := time.Now().UTC()
	id, _ := NewUserHandle()
	if err := s.SavePending(&Pending{User: User{ID: id, Name: "eve", DisplayName: "Eve", CreatedAt: now}, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := s.RejectPending("eve"); err != nil {
		t.Fatalf("RejectPending: %v", err)
	}
	if err := s.RejectPending("eve"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("RejectPending(missing): want fs.ErrNotExist, got %v", err)
	}
}

func TestSessionLifecycle(t *testing.T) {
	s := New(t.TempDir())
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	sess, err := s.NewSession("frank", time.Hour, now)
	if err != nil {
		t.Fatal(err)
	}
	got, ok, err := s.GetSession(sess.Token, now)
	if err != nil || !ok || got.Username != "frank" {
		t.Fatalf("GetSession: %+v ok=%v err=%v", got, ok, err)
	}
	// Expired sessions are reported as not found, and the file is cleaned up.
	if _, ok, _ := s.GetSession(sess.Token, now.Add(2*time.Hour)); ok {
		t.Fatal("expired session must not be returned")
	}
	if _, ok, _ := s.GetSession(sess.Token, now); ok {
		t.Fatal("expired session must have been deleted")
	}
}

func TestDeleteSessionEvictsCache(t *testing.T) {
	s := New(t.TempDir())
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	sess, err := s.NewSession("frank", time.Hour, now)
	if err != nil {
		t.Fatal(err)
	}
	// Prime the cache.
	if _, ok, err := s.GetSession(sess.Token, now); err != nil || !ok {
		t.Fatalf("GetSession: ok=%v err=%v", ok, err)
	}
	if err := s.DeleteSession(sess.Token); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	// Logout must take effect immediately, not after the cache TTL.
	if _, ok, _ := s.GetSession(sess.Token, now); ok {
		t.Fatal("deleted session served from cache")
	}
}

func TestTransientPopAndExpiry(t *testing.T) {
	s := New(t.TempDir())
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	sd := webauthn.SessionData{Challenge: "abc"}
	tr, err := s.NewTransient(sd, "grace", time.Minute, now)
	if err != nil {
		t.Fatal(err)
	}
	// First Pop succeeds.
	got, ok, err := s.PopTransient(tr.ID, now)
	if err != nil || !ok || got.Session.Challenge != "abc" {
		t.Fatalf("PopTransient: %+v ok=%v err=%v", got, ok, err)
	}
	// Second Pop is a miss (Pop deletes the file).
	if _, ok, _ := s.PopTransient(tr.ID, now); ok {
		t.Fatal("PopTransient must consume the transient")
	}
	// Expired transient is rejected and removed.
	tr2, err := s.NewTransient(sd, "harold", time.Minute, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.PopTransient(tr2.ID, now.Add(2*time.Minute)); ok {
		t.Fatal("expired transient must not be returned")
	}
}

func TestCleanupExpired(t *testing.T) {
	s := New(t.TempDir())
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	live, _ := s.NewSession("ivy", time.Hour, now)
	dead, _ := s.NewSession("jay", time.Minute, now)
	if err := s.CleanupExpired(now.Add(30 * time.Minute)); err != nil {
		t.Fatalf("CleanupExpired: %v", err)
	}
	if _, ok, _ := s.GetSession(live.Token, now.Add(30*time.Minute)); !ok {
		t.Fatal("live session was deleted")
	}
	if _, ok, _ := s.GetSession(dead.Token, now.Add(30*time.Minute)); ok {
		t.Fatal("expired session should be gone")
	}
}

// withClockForTesting replaces the store's internal clock with a mock. Only for
// use in tests - the function sets nowFn directly since we deleted the exported
// WithClock option to avoid dead code.
func withClockForTesting(s *Store, nowFn func() time.Time) {
	s.nowFn = nowFn
}
