package store

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/guettli/agentloop/internal/configdb"
)

// dbBackend adapts configdb to Backend for these tests, the same way the
// daemon's configDBWebUI does.
type dbBackend struct{ db *configdb.Store }

func (d dbBackend) Get(kind, key string) ([]byte, bool, error) { return d.db.WebUIGet(kind, key) }
func (d dbBackend) Put(kind, key string, b []byte) error       { return d.db.WebUIPut(kind, key, b) }
func (d dbBackend) Delete(kind, key string) (bool, error)      { return d.db.WebUIDelete(kind, key) }
func (d dbBackend) Ping() error                                { _, err := d.db.SchemaVersion(); return err }
func (d dbBackend) List(kind string) ([]Object, error) {
	rows, err := d.db.WebUIList(kind)
	if err != nil {
		return nil, err
	}
	out := make([]Object, len(rows))
	for i, r := range rows {
		out[i] = Object{Key: r.Key, Data: r.Data}
	}
	return out, nil
}

func newDBBackend(t *testing.T) dbBackend {
	t.Helper()
	db, err := configdb.Open(filepath.Join(t.TempDir(), "config.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return dbBackend{db: db}
}

// exerciseStore runs every record kind through the Store, so both backends are
// held to the same behaviour.
func exerciseStore(t *testing.T, s *Store) {
	t.Helper()
	now := time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)

	if err := s.Ping(); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	// pending -> approve -> user
	if err := s.SavePending(&Pending{User: User{ID: []byte("h-alice"), Name: "alice"}, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if p, _ := s.ListPending(); len(p) != 1 {
		t.Fatalf("ListPending = %v", p)
	}
	if _, err := s.Approve("alice"); err != nil {
		t.Fatal(err)
	}
	if err := s.SavePending(&Pending{User: User{Name: "alice"}}); err == nil {
		t.Fatal("SavePending over an approved user must fail")
	}
	if p, _ := s.ListPending(); len(p) != 0 {
		t.Fatalf("pending left after Approve: %v", p)
	}
	if u, err := s.GetUserByHandle([]byte("h-alice")); err != nil || u.Name != "alice" {
		t.Fatalf("GetUserByHandle = %v, %v", u, err)
	}
	if err := s.SaveUser(&User{ID: []byte("h-bob"), Name: "bob"}); err != nil {
		t.Fatal(err)
	}
	if us, _ := s.ListUsers(); len(us) != 2 || us[0].Name != "alice" || us[1].Name != "bob" {
		t.Fatalf("ListUsers = %v", us)
	}
	if err := s.RejectPending("nobody"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("RejectPending(missing) = %v", err)
	}

	// sessions and transients, including expiry cleanup
	sess, err := s.NewSession("alice", time.Hour, now)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok, err := s.GetSession(sess.Token, now); err != nil || !ok || got.Username != "alice" {
		t.Fatalf("GetSession = %v %v %v", got, ok, err)
	}
	old, _ := s.NewSession("bob", time.Minute, now.Add(-time.Hour))
	tr, err := s.NewTransient(sess2(), "alice", time.Minute, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CleanupExpired(now); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.b.Get(kindSessions, old.Token); ok {
		t.Fatal("expired session survived CleanupExpired")
	}
	if _, ok, _ := s.PopTransient(tr.ID, now); !ok {
		t.Fatal("PopTransient lost a live transient")
	}
	if _, ok, _ := s.PopTransient(tr.ID, now); ok {
		t.Fatal("PopTransient must delete")
	}
	if err := s.DeleteSession(sess.Token); err != nil {
		t.Fatal(err)
	}

	// tokens
	tok, plain, err := s.NewToken("alice", "ci", []string{TokenScopeRead}, time.Time{}, now)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok, err := s.LookupToken(plain, now); err != nil || !ok || got.ID != tok.ID {
		t.Fatalf("LookupToken = %v %v %v", got, ok, err)
	}
	if ts, _ := s.ListTokens(); len(ts) != 1 {
		t.Fatalf("ListTokens = %v", ts)
	}
	if err := s.DeleteToken(tok.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteToken(tok.ID); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("DeleteToken twice = %v", err)
	}

	// SSH keys and forge identities
	if err := s.AddSSHKey("alice", SSHKey{ID: "k1", Fingerprint: "SHA256:x", AuthorizedKey: "ssh-ed25519 AAAA"}); err != nil {
		t.Fatal(err)
	}
	if ks, _ := s.ListSSHKeys("alice"); len(ks) != 1 {
		t.Fatalf("ListSSHKeys = %v", ks)
	}
	if ok, err := s.DeleteSSHKey("alice", "k1"); err != nil || !ok {
		t.Fatalf("DeleteSSHKey = %v %v", ok, err)
	}
	if err := s.PutForgeIdentity(&ForgeIdentity{Username: "alice", Provider: "github", Domain: "github.com", TokenEnc: "e1"}); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.UpdateForgeIdentity("alice", "e1", func(fi *ForgeIdentity) { fi.Domain = "example.org" }); err != nil || !ok {
		t.Fatalf("UpdateForgeIdentity = %v %v", ok, err)
	}
	if fi, ok, _ := s.GetForgeIdentity("alice"); !ok || fi.Domain != "example.org" {
		t.Fatalf("GetForgeIdentity = %v %v", fi, ok)
	}
	if err := s.DeleteForgeIdentity("alice"); err != nil {
		t.Fatal(err)
	}
	if fis, _ := s.ListForgeIdentities(); len(fis) != 0 {
		t.Fatalf("ListForgeIdentities = %v", fis)
	}

	// DeleteUser
	if err := s.DeleteUser("bob"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteUser("bob"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("DeleteUser twice = %v", err)
	}
}

func TestStoreOnDirBackend(t *testing.T) { exerciseStore(t, New(t.TempDir())) }

func TestStoreOnConfigDBBackend(t *testing.T) { exerciseStore(t, NewWithBackend(newDBBackend(t))) }

// MigrateDir moves a directory-layout store into a backend unchanged, keeps
// the directory as a backup, and is a no-op afterwards.
func TestMigrateDir(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "webui")
	now := time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)
	old := New(dir)
	if err := old.SaveUser(&User{ID: []byte("h"), Name: "alice"}); err != nil {
		t.Fatal(err)
	}
	sess, _ := old.NewSession("alice", time.Hour, now)
	_, plain, _ := old.NewToken("alice", "ci", []string{TokenScopeRead}, time.Time{}, now)
	if err := old.PutForgeIdentity(&ForgeIdentity{Username: "alice", Provider: "github", Domain: "github.com", TokenEnc: "e"}); err != nil {
		t.Fatal(err)
	}

	b := newDBBackend(t)
	n, err := MigrateDir(dir, b, "20261122T120000Z")
	if err != nil {
		t.Fatal(err)
	}
	if n != 3 { // user, token, forge identity; the session is left behind
		t.Fatalf("migrated %d records, want 3", n)
	}
	if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("old dir still in place: %v", err)
	}
	if _, err := os.Stat(dir + ".migrated-20261122T120000Z"); err != nil {
		t.Fatalf("backup dir missing: %v", err)
	}

	s := NewWithBackend(b)
	if _, ok, _ := s.GetUser("alice"); !ok {
		t.Fatal("user lost")
	}
	if _, ok, _ := s.GetSession(sess.Token, now); ok {
		t.Fatal("sessions are not migrated (they expire; the old files were keyed by the plaintext)")
	}
	if _, ok, _ := s.LookupToken(plain, now); !ok {
		t.Fatal("token lost")
	}
	if _, ok, _ := s.GetForgeIdentity("alice"); !ok {
		t.Fatal("forge identity lost")
	}

	if n, err := MigrateDir(dir, b, "later"); err != nil || n != 0 {
		t.Fatalf("second MigrateDir = %d, %v; want a no-op", n, err)
	}
}

// A migration interrupted before the rename completes on the next start
// without overwriting what the backend already holds.
func TestMigrateDirResumes(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "webui")
	old := New(dir)
	if err := old.SaveUser(&User{ID: []byte("h"), Name: "alice", DisplayName: "from-dir"}); err != nil {
		t.Fatal(err)
	}
	b := newDBBackend(t)
	s := NewWithBackend(b)
	if err := s.SaveUser(&User{ID: []byte("h"), Name: "alice", DisplayName: "already-in-db"}); err != nil {
		t.Fatal(err)
	}
	if n, err := MigrateDir(dir, b, "x"); err != nil || n != 0 {
		t.Fatalf("MigrateDir = %d, %v", n, err)
	}
	if u, _, _ := s.GetUser("alice"); u.DisplayName != "already-in-db" {
		t.Fatalf("MigrateDir overwrote the backend: %q", u.DisplayName)
	}
}

// A corrupt record stops the migration before the directory is renamed, so
// nothing is silently dropped.
func TestMigrateDirRejectsCorruptRecord(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "webui")
	if err := os.MkdirAll(filepath.Join(dir, kindUsers), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, kindUsers, "alice.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := MigrateDir(dir, newDBBackend(t), "x"); err == nil {
		t.Fatal("MigrateDir must fail on a corrupt record")
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("dir must stay in place after a failed migration: %v", err)
	}
}

func sess2() webauthn.SessionData { return webauthn.SessionData{Challenge: "c"} }

// Session and challenge records are keyed by a hash and hold no plaintext, so
// the off-site config DB replica cannot be replayed as a login.
func TestSessionStoredWithoutPlaintext(t *testing.T) {
	b := newDBBackend(t)
	s := NewWithBackend(b)
	now := time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)
	sess, err := s.NewSession("alice", time.Hour, now)
	if err != nil {
		t.Fatal(err)
	}
	tr, err := s.NewTransient(sess2(), "alice", time.Minute, now)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ kind, secret string }{{kindSessions, sess.Token}, {kindTransient, tr.ID}} {
		objs, err := b.List(c.kind)
		if err != nil || len(objs) != 1 {
			t.Fatalf("%s: %v %v", c.kind, objs, err)
		}
		if objs[0].Key == c.secret || strings.Contains(string(objs[0].Data), c.secret) {
			t.Fatalf("%s record exposes the plaintext: key=%s data=%s", c.kind, objs[0].Key, objs[0].Data)
		}
	}
	got, ok, err := s.GetSession(sess.Token, now)
	if err != nil || !ok || got.Token != sess.Token || got.Username != "alice" {
		t.Fatalf("GetSession = %+v %v %v", got, ok, err)
	}
	if err := s.DeleteSession(sess.Token); err != nil {
		t.Fatal(err)
	}
	if objs, _ := b.List(kindSessions); len(objs) != 0 {
		t.Fatalf("DeleteSession left %v", objs)
	}
	if got, ok, _ := s.PopTransient(tr.ID, now); !ok || got.ID != tr.ID {
		t.Fatalf("PopTransient = %+v %v", got, ok)
	}
}

// A key from request input must not escape its kind directory: a session
// cookie of "../users/alice" used to read (and then delete) users/alice.json.
func TestDirBackendRejectsTraversal(t *testing.T) {
	dir := t.TempDir()
	s := New(dir)
	if err := s.SaveUser(&User{ID: []byte("h"), Name: "alice"}); err != nil {
		t.Fatal(err)
	}
	b := dirBackend{dir: dir}
	for _, key := range []string{"../users/alice", "..", "a/b", `a\b`, ""} {
		if _, _, err := b.Get(kindSessions, key); err == nil {
			t.Errorf("Get(%q) accepted", key)
		}
		if _, err := b.Delete(kindSessions, key); err == nil {
			t.Errorf("Delete(%q) accepted", key)
		}
	}
	if _, ok, _ := s.GetUser("alice"); !ok {
		t.Fatal("user deleted through a traversal key")
	}
}
