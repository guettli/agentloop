package store

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

func newPubKey(t *testing.T) string {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sp, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sp)))
}

func TestParseSSHKey(t *testing.T) {
	now := time.Date(2026, 11, 17, 0, 0, 0, 0, time.UTC)
	line := newPubKey(t)
	k, err := ParseSSHKey("  "+line+" alice@laptop\x07 \n", now)
	if err != nil {
		t.Fatal(err)
	}
	if k.AuthorizedKey != line+" alice@laptop" || k.Comment != "alice@laptop" {
		t.Errorf("key = %+v", k)
	}
	if !strings.HasPrefix(k.Fingerprint, "SHA256:") || strings.ContainsAny(k.ID, "+/:=") || k.ID == "" {
		t.Errorf("fingerprint %q id %q", k.Fingerprint, k.ID)
	}
	for name, bad := range map[string]string{
		"empty":    "",
		"garbage":  "ssh-ed25519 notbase64",
		"options":  `command="/bin/true" ` + line,
		"two keys": line + "\n" + newPubKey(t),
		"private":  "-----BEGIN OPENSSH PRIVATE KEY-----",
	} {
		if _, err := ParseSSHKey(bad, now); !errors.Is(err, ErrInvalidSSHKey) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestSSHOnlyTokenScopes(t *testing.T) {
	if got, _ := normaliseScopes([]string{TokenScopeSSH}); !SSHOnly(got) {
		t.Errorf("ssh alone = %v, want only ssh", got)
	}
	got, _ := normaliseScopes([]string{TokenScopeSSH, TokenScopeAct})
	if SSHOnly(got) || len(got) != 3 {
		t.Errorf("ssh+act = %v, want read too", got)
	}
	if got, _ := normaliseScopes(nil); SSHOnly(got) || len(got) != 1 {
		t.Errorf("default = %v", got)
	}
}

func TestSSHKeyStore(t *testing.T) {
	s := New(t.TempDir())
	now := time.Now()
	if keys, err := s.ListSSHKeys("alice"); err != nil || len(keys) != 0 {
		t.Fatalf("empty list = %v, %v", keys, err)
	}
	a, _ := ParseSSHKey(newPubKey(t), now)
	b, _ := ParseSSHKey(newPubKey(t), now)
	if err := s.AddSSHKey("alice", *a); err != nil {
		t.Fatal(err)
	}
	if err := s.AddSSHKey("alice", *a); !errors.Is(err, ErrSSHKeyExists) {
		t.Errorf("duplicate: %v", err)
	}
	if err := s.AddSSHKey("alice", *b); err != nil {
		t.Fatal(err)
	}
	if keys, _ := s.ListSSHKeys("bob"); len(keys) != 0 {
		t.Errorf("bob sees alice's keys: %v", keys)
	}
	if ok, err := s.DeleteSSHKey("bob", a.ID); ok || err != nil {
		t.Errorf("bob deleted alice's key: %v %v", ok, err)
	}
	if ok, err := s.DeleteSSHKey("alice", a.ID); !ok || err != nil {
		t.Errorf("delete: %v %v", ok, err)
	}
	keys, _ := s.ListSSHKeys("alice")
	if len(keys) != 1 || keys[0].ID != b.ID {
		t.Errorf("after delete: %v", keys)
	}
	if _, err := s.ListSSHKeys("../x"); err == nil {
		t.Error("bad username accepted")
	}
	for i := 1; i < MaxSSHKeys; i++ {
		k, _ := ParseSSHKey(newPubKey(t), now)
		if err := s.AddSSHKey("alice", *k); err != nil {
			t.Fatal(err)
		}
	}
	k, _ := ParseSSHKey(newPubKey(t), now)
	if err := s.AddSSHKey("alice", *k); !errors.Is(err, ErrTooManySSHKeys) {
		t.Errorf("limit: %v", err)
	}
}
