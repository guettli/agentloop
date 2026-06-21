package store

import (
	"crypto/rand"
	"encoding/base64"
	"testing"
	"time"
)

func mustKey(t *testing.T) []byte {
	t.Helper()
	key := make([]byte, EncryptionKeyBytes)
	if _, err := rand.Read(key); err != nil {
		t.Fatalf("rand: %v", err)
	}
	return key
}

func TestEncryptDecryptRoundTrip(t *testing.T) {
	key := mustKey(t)
	plaintext := "agl_super_secret_pat_value"
	enc, err := EncryptToken(key, plaintext)
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	if enc == plaintext {
		t.Fatal("ciphertext equals plaintext")
	}
	got, err := DecryptToken(key, enc)
	if err != nil {
		t.Fatalf("decrypt: %v", err)
	}
	if got != plaintext {
		t.Fatalf("round-trip mismatch: got %q want %q", got, plaintext)
	}
}

func TestEncryptNonceIsRandom(t *testing.T) {
	key := mustKey(t)
	a, err := EncryptToken(key, "same")
	if err != nil {
		t.Fatal(err)
	}
	b, err := EncryptToken(key, "same")
	if err != nil {
		t.Fatal(err)
	}
	if a == b {
		t.Fatal("two encryptions of the same plaintext produced identical ciphertext; nonce reuse")
	}
}

func TestDecryptWrongKeyFails(t *testing.T) {
	key := mustKey(t)
	other := mustKey(t)
	enc, err := EncryptToken(key, "secret")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecryptToken(other, enc); err == nil {
		t.Fatal("decrypt with wrong key should fail")
	}
}

func TestDecryptCorruptFails(t *testing.T) {
	key := mustKey(t)
	if _, err := DecryptToken(key, "not-base64!!"); err == nil {
		t.Fatal("decrypt of non-base64 should fail")
	}
	if _, err := DecryptToken(key, base64.StdEncoding.EncodeToString([]byte("short"))); err == nil {
		t.Fatal("decrypt of too-short blob should fail")
	}
}

func TestParseEncryptionKey(t *testing.T) {
	// Empty is allowed (forge connect disabled).
	if key, err := ParseEncryptionKey(""); err != nil || key != nil {
		t.Fatalf("empty key: got (%v, %v), want (nil, nil)", key, err)
	}
	// Wrong length is rejected.
	short := base64.StdEncoding.EncodeToString(make([]byte, 16))
	if _, err := ParseEncryptionKey(short); err == nil {
		t.Fatal("16-byte key should be rejected")
	}
	// Not base64 is rejected.
	if _, err := ParseEncryptionKey("@@@"); err == nil {
		t.Fatal("invalid base64 should be rejected")
	}
	// Valid 32-byte key round-trips.
	good := base64.StdEncoding.EncodeToString(make([]byte, EncryptionKeyBytes))
	key, err := ParseEncryptionKey(good)
	if err != nil {
		t.Fatalf("valid key: %v", err)
	}
	if len(key) != EncryptionKeyBytes {
		t.Fatalf("key length = %d, want %d", len(key), EncryptionKeyBytes)
	}
}

func TestForgeIdentityCRUD(t *testing.T) {
	s := New(t.TempDir())
	key := mustKey(t)

	if _, ok, err := s.GetForgeIdentity("alice"); err != nil || ok {
		t.Fatalf("missing identity: got (ok=%v, err=%v), want (false, nil)", ok, err)
	}

	enc, err := EncryptToken(key, "agl_pat")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	fi := &ForgeIdentity{
		Username:       "alice",
		Provider:       ForgeProviderGitHub,
		Domain:         "github.com",
		Login:          "alice-gh",
		TokenEnc:       enc,
		Scopes:         []string{"repo"},
		AddedAt:        now,
		LastVerifiedAt: now,
	}
	if err := s.PutForgeIdentity(fi); err != nil {
		t.Fatalf("put: %v", err)
	}

	got, ok, err := s.GetForgeIdentity("alice")
	if err != nil || !ok {
		t.Fatalf("get after put: ok=%v err=%v", ok, err)
	}
	if got.Login != "alice-gh" || got.Provider != ForgeProviderGitHub || got.Domain != "github.com" {
		t.Fatalf("identity fields wrong: %+v", got)
	}
	pat, err := DecryptToken(key, got.TokenEnc)
	if err != nil || pat != "agl_pat" {
		t.Fatalf("decrypt stored token: pat=%q err=%v", pat, err)
	}

	all, err := s.ListForgeIdentities()
	if err != nil || len(all) != 1 {
		t.Fatalf("list: len=%d err=%v", len(all), err)
	}

	if err := s.DeleteForgeIdentity("alice"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, ok, _ := s.GetForgeIdentity("alice"); ok {
		t.Fatal("identity still present after delete")
	}
	// Delete is idempotent.
	if err := s.DeleteForgeIdentity("alice"); err != nil {
		t.Fatalf("second delete should be no-op: %v", err)
	}
}

func TestForgeIdentityRejectsBadUsername(t *testing.T) {
	s := New(t.TempDir())
	if err := s.PutForgeIdentity(&ForgeIdentity{Username: "../escape"}); err == nil {
		t.Fatal("bad username should be rejected")
	}
	if _, _, err := s.GetForgeIdentity("../escape"); err == nil {
		t.Fatal("bad username should be rejected on get")
	}
}
