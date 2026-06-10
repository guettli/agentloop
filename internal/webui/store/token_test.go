package store

import (
	"errors"
	"io/fs"
	"strings"
	"testing"
	"time"
)

func TestNewTokenAndLookup(t *testing.T) {
	s := New(t.TempDir())
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	tok, plain, err := s.NewToken("alice", "ci ingest", []string{TokenScopeRead}, time.Time{}, now)
	if err != nil {
		t.Fatalf("NewToken: %v", err)
	}
	if !strings.HasPrefix(plain, TokenPlaintextPrefix) {
		t.Fatalf("plaintext %q missing %q prefix", plain, TokenPlaintextPrefix)
	}
	if tok.Hash == "" {
		t.Fatal("Hash unset")
	}
	if strings.Contains(tok.Hash, plain) || tok.Hash == plain {
		t.Fatal("Hash must not echo the plaintext")
	}
	// Plaintext resolves to the stored record.
	got, ok, err := s.LookupToken(plain, now)
	if err != nil || !ok {
		t.Fatalf("LookupToken: ok=%v err=%v", ok, err)
	}
	if got.ID != tok.ID || got.Username != "alice" {
		t.Errorf("LookupToken returned %+v", got)
	}
	if got.LastUsedAt.IsZero() {
		t.Error("LookupToken must update LastUsedAt on success")
	}
	// "read" is always granted, "act" is not.
	if !got.HasScope(TokenScopeRead) || got.HasScope(TokenScopeAct) {
		t.Errorf("Scopes=%v, want only read", got.Scopes)
	}
	// A wrong plaintext returns (nil, false, nil) — never the persisted record.
	if _, ok, err := s.LookupToken(plain+"-tampered", now); err != nil || ok {
		t.Errorf("LookupToken(tampered): ok=%v err=%v", ok, err)
	}
	if _, ok, err := s.LookupToken("", now); err != nil || ok {
		t.Errorf("LookupToken(empty): ok=%v err=%v", ok, err)
	}
}

func TestTokenExpiry(t *testing.T) {
	s := New(t.TempDir())
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	_, plain, err := s.NewToken("alice", "short", []string{TokenScopeRead}, now.Add(time.Minute), now)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.LookupToken(plain, now); err != nil || !ok {
		t.Fatalf("LookupToken before expiry: ok=%v err=%v", ok, err)
	}
	// After ExpiresAt the lookup must miss; the spec says revoked/expired tokens
	// produce a 401 — they should be indistinguishable from an unknown token.
	if _, ok, err := s.LookupToken(plain, now.Add(2*time.Minute)); err != nil || ok {
		t.Fatalf("LookupToken after expiry: ok=%v err=%v", ok, err)
	}
}

func TestTokenScopesNormalisation(t *testing.T) {
	s := New(t.TempDir())
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	tok, _, err := s.NewToken("alice", "writer", []string{TokenScopeAct}, time.Time{}, now)
	if err != nil {
		t.Fatalf("NewToken: %v", err)
	}
	// "read" is always implicitly present.
	if !tok.HasScope(TokenScopeRead) || !tok.HasScope(TokenScopeAct) {
		t.Errorf("Scopes=%v, want read+act", tok.Scopes)
	}
	if _, _, err := s.NewToken("alice", "bad", []string{"admin"}, time.Time{}, now); err == nil {
		t.Error("NewToken must reject unknown scopes")
	}
	if _, _, err := s.NewToken("alice", "", []string{TokenScopeRead}, time.Time{}, now); err == nil {
		t.Error("NewToken must reject empty name")
	}
	if _, _, err := s.NewToken("alice", strings.Repeat("x", 200), []string{TokenScopeRead}, time.Time{}, now); err == nil {
		t.Error("NewToken must reject overly long name")
	}
}

func TestDeleteTokenRevokes(t *testing.T) {
	s := New(t.TempDir())
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	tok, plain, err := s.NewToken("alice", "ci", []string{TokenScopeRead}, time.Time{}, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteToken(tok.ID); err != nil {
		t.Fatalf("DeleteToken: %v", err)
	}
	// Revoked tokens look identical to unknown tokens.
	if _, ok, err := s.LookupToken(plain, now); err != nil || ok {
		t.Errorf("LookupToken after revoke: ok=%v err=%v", ok, err)
	}
	// Double-revoke is a 404.
	if err := s.DeleteToken(tok.ID); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("DeleteToken(missing): want fs.ErrNotExist, got %v", err)
	}
}

func TestListTokensNewestFirst(t *testing.T) {
	s := New(t.TempDir())
	base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	for i, off := range []time.Duration{0, time.Minute, 2 * time.Minute} {
		if _, _, err := s.NewToken("alice", "n"+string(rune('a'+i)), []string{TokenScopeRead}, time.Time{}, base.Add(off)); err != nil {
			t.Fatal(err)
		}
	}
	all, err := s.ListTokens()
	if err != nil {
		t.Fatalf("ListTokens: %v", err)
	}
	if len(all) != 3 {
		t.Fatalf("len=%d, want 3", len(all))
	}
	if !all[0].CreatedAt.After(all[1].CreatedAt) || !all[1].CreatedAt.After(all[2].CreatedAt) {
		t.Errorf("not newest-first: %+v", all)
	}
}
