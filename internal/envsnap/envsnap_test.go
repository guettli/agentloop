package envsnap

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/guettli/agentloop/internal/sessionsnap"
)

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

// newOriginAndClone builds a bare "forge" repo with one commit on main and a
// working clone of it, mirroring a fresh worker clone (origin/<branch> tracked).
func newOriginAndClone(t *testing.T) (origin, clone string) {
	t.Helper()
	root := t.TempDir()
	origin = filepath.Join(root, "origin.git")
	git(t, root, "init", "--bare", "--initial-branch=main", "origin.git")

	seed := filepath.Join(root, "seed")
	git(t, root, "clone", origin, "seed")
	if err := os.WriteFile(filepath.Join(seed, "base.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, seed, "add", "-A")
	git(t, seed, "commit", "-m", "base")
	git(t, seed, "push", "origin", "HEAD:main")

	clone = filepath.Join(root, "clone")
	git(t, root, "clone", "--branch", "main", origin, "clone")
	return origin, clone
}

func writeSessions(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "s1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "s1", "conv.json"), []byte(`{"turns":3}`), 0o644); err != nil {
		t.Fatal(err)
	}
}

func packUnpack(t *testing.T, packOpt PackOptions, unpackOpt UnpackOptions) (PackResult, error) {
	t.Helper()
	var buf bytes.Buffer
	res, err := Pack(context.Background(), &buf, packOpt)
	if err != nil {
		return res, err
	}
	_, err = Unpack(context.Background(), &buf, unpackOpt)
	return res, err
}

// TestRoundTripUncommitted: the agent left staged, unstaged and untracked edits;
// they must reappear in a fresh clone at the same base.
func TestRoundTripUncommitted(t *testing.T) {
	_, clone := newOriginAndClone(t)
	// tracked edit + new untracked file + deletion of base.txt.
	if err := os.WriteFile(filepath.Join(clone, "feature.go"), []byte("package x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(clone, "base.txt")); err != nil {
		t.Fatal(err)
	}

	sessions := t.TempDir()
	writeSessions(t, sessions)

	var buf bytes.Buffer
	res, err := Pack(context.Background(), &buf, PackOptions{SessionsDir: sessions, CloneDir: clone})
	if err != nil {
		t.Fatalf("Pack: %v", err)
	}
	if !res.HasCode {
		t.Fatalf("expected HasCode, got %+v", res)
	}

	// Fresh clone at the same base.
	fresh := filepath.Join(t.TempDir(), "fresh")
	origin := git(t, clone, "remote", "get-url", "origin")
	git(t, filepath.Dir(fresh), "clone", "--branch", "main", trim(origin), "fresh")
	restoredSessions := t.TempDir()

	if _, err := Unpack(context.Background(), &buf, UnpackOptions{SessionsDir: restoredSessions, CloneDir: fresh}); err != nil {
		t.Fatalf("Unpack: %v", err)
	}

	if got, err := os.ReadFile(filepath.Join(fresh, "feature.go")); err != nil || string(got) != "package x\n" {
		t.Fatalf("feature.go not restored: %q err=%v", got, err)
	}
	if _, err := os.Stat(filepath.Join(fresh, "base.txt")); !os.IsNotExist(err) {
		t.Fatalf("base.txt deletion not replayed (err=%v)", err)
	}
	if got, err := os.ReadFile(filepath.Join(restoredSessions, "s1", "conv.json")); err != nil || string(got) != `{"turns":3}` {
		t.Fatalf("session not restored: %q err=%v", got, err)
	}
}

// TestRoundTripCommitted: the agent committed locally but never pushed; the
// commit's tree must be replayed onto the fresh clone.
func TestRoundTripCommitted(t *testing.T) {
	_, clone := newOriginAndClone(t)
	if err := os.WriteFile(filepath.Join(clone, "done.txt"), []byte("finished\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, clone, "add", "-A")
	git(t, clone, "commit", "-m", "feature complete")

	fresh := filepath.Join(t.TempDir(), "fresh")
	origin := trim(git(t, clone, "remote", "get-url", "origin"))
	git(t, filepath.Dir(fresh), "clone", "--branch", "main", origin, "fresh")

	if _, err := packUnpack(t,
		PackOptions{CloneDir: clone},
		UnpackOptions{CloneDir: fresh},
	); err != nil {
		t.Fatalf("packUnpack: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(fresh, "done.txt")); err != nil || string(got) != "finished\n" {
		t.Fatalf("committed work not replayed: %q err=%v", got, err)
	}
}

// TestReplayOntoAdvancedBase: base-branch commits landed while the run was in
// flight; a non-conflicting agent delta must still merge onto the new tip.
func TestReplayOntoAdvancedBase(t *testing.T) {
	origin, clone := newOriginAndClone(t)
	// Agent edits feature.go.
	if err := os.WriteFile(filepath.Join(clone, "feature.go"), []byte("package x\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	if _, err := Pack(context.Background(), &buf, PackOptions{CloneDir: clone}); err != nil {
		t.Fatalf("Pack: %v", err)
	}

	// Meanwhile, an unrelated commit lands on main (touching a different file).
	other := filepath.Join(t.TempDir(), "other")
	git(t, filepath.Dir(other), "clone", "--branch", "main", origin, "other")
	if err := os.WriteFile(filepath.Join(other, "unrelated.txt"), []byte("meanwhile\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, other, "add", "-A")
	git(t, other, "commit", "-m", "unrelated base change")
	git(t, other, "push", "origin", "HEAD:main")

	// Fresh clone now at the advanced tip.
	fresh := filepath.Join(t.TempDir(), "fresh")
	git(t, filepath.Dir(fresh), "clone", "--branch", "main", origin, "fresh")

	if _, err := Unpack(context.Background(), &buf, UnpackOptions{CloneDir: fresh}); err != nil {
		t.Fatalf("Unpack onto advanced base: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(fresh, "feature.go")); err != nil || string(got) != "package x\n" {
		t.Fatalf("agent delta lost after base advance: %q err=%v", got, err)
	}
	if _, err := os.Stat(filepath.Join(fresh, "unrelated.txt")); err != nil {
		t.Fatalf("base commit missing after replay: %v", err)
	}
}

// TestReplayConflictResumesOnCleanBase: the agent and the base both changed the
// same lines. Unpack must report *ConflictError, but rather than leave a broken
// tree it rolls the clone back to a pristine base checkout — and the session
// tree is still fully restored, so the caller can resume session-only.
func TestReplayConflictResumesOnCleanBase(t *testing.T) {
	origin, clone := newOriginAndClone(t)
	if err := os.WriteFile(filepath.Join(clone, "base.txt"), []byte("agent version\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// An untracked file the failed apply would stage; it must not survive the
	// rollback either.
	if err := os.WriteFile(filepath.Join(clone, "extra.txt"), []byte("new\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sessions := t.TempDir()
	writeSessions(t, sessions)

	var buf bytes.Buffer
	if _, err := Pack(context.Background(), &buf, PackOptions{SessionsDir: sessions, CloneDir: clone}); err != nil {
		t.Fatalf("Pack: %v", err)
	}

	other := filepath.Join(t.TempDir(), "other")
	git(t, filepath.Dir(other), "clone", "--branch", "main", origin, "other")
	if err := os.WriteFile(filepath.Join(other, "base.txt"), []byte("base version\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, other, "add", "-A")
	git(t, other, "commit", "-m", "conflicting base change")
	git(t, other, "push", "origin", "HEAD:main")

	fresh := filepath.Join(t.TempDir(), "fresh")
	git(t, filepath.Dir(fresh), "clone", "--branch", "main", origin, "fresh")
	restoredSessions := t.TempDir()

	_, err := Unpack(context.Background(), &buf, UnpackOptions{SessionsDir: restoredSessions, CloneDir: fresh})
	var conflict *ConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("expected *ConflictError, got %v", err)
	}
	// The clone is pristine base: the conflicting file holds the base version
	// (no conflict markers), the staged untracked file is gone, and the tree is
	// clean.
	if got, err := os.ReadFile(filepath.Join(fresh, "base.txt")); err != nil || string(got) != "base version\n" {
		t.Fatalf("clone not rolled back to base: base.txt=%q err=%v", got, err)
	}
	if _, err := os.Stat(filepath.Join(fresh, "extra.txt")); !os.IsNotExist(err) {
		t.Fatalf("apply's staged file survived rollback (err=%v)", err)
	}
	if status := trim(git(t, fresh, "status", "--porcelain")); status != "" {
		t.Fatalf("clone not clean after rollback: %q", status)
	}
	// The session tree still round-trips despite the code conflict.
	if got, err := os.ReadFile(filepath.Join(restoredSessions, "s1", "conv.json")); err != nil || string(got) != `{"turns":3}` {
		t.Fatalf("session not restored on conflict: %q err=%v", got, err)
	}
}

// TestSizeCapSkipsCodeKeepsSession: an oversized delta is dropped but the
// session tree still round-trips, and the skip is surfaced.
func TestSizeCapSkipsCodeKeepsSession(t *testing.T) {
	_, clone := newOriginAndClone(t)
	big := bytes.Repeat([]byte("x"), 4096)
	if err := os.WriteFile(filepath.Join(clone, "big.bin"), big, 0o644); err != nil {
		t.Fatal(err)
	}
	sessions := t.TempDir()
	writeSessions(t, sessions)

	var buf bytes.Buffer
	res, err := Pack(context.Background(), &buf, PackOptions{SessionsDir: sessions, CloneDir: clone, MaxCodeBytes: 1024})
	if err != nil {
		t.Fatalf("Pack: %v", err)
	}
	if !res.CodeSkipped || res.HasCode {
		t.Fatalf("expected code skipped, got %+v", res)
	}

	fresh := filepath.Join(t.TempDir(), "fresh")
	origin := trim(git(t, clone, "remote", "get-url", "origin"))
	git(t, filepath.Dir(fresh), "clone", "--branch", "main", origin, "fresh")
	restoredSessions := t.TempDir()
	if _, err := Unpack(context.Background(), &buf, UnpackOptions{SessionsDir: restoredSessions, CloneDir: fresh}); err != nil {
		t.Fatalf("Unpack: %v", err)
	}
	if _, err := os.Stat(filepath.Join(fresh, "big.bin")); !os.IsNotExist(err) {
		t.Fatalf("oversized code should have been skipped, but big.bin exists")
	}
	if _, err := os.Stat(filepath.Join(restoredSessions, "s1", "conv.json")); err != nil {
		t.Fatalf("session should still round-trip when code is skipped: %v", err)
	}
}

// TestPackNoCloneSessionOnly: the session-only path (no clone) still works, and
// unpacks with no code replay.
func TestPackNoCloneSessionOnly(t *testing.T) {
	sessions := t.TempDir()
	writeSessions(t, sessions)
	restored := t.TempDir()
	res, err := packUnpack(t,
		PackOptions{SessionsDir: sessions},
		UnpackOptions{SessionsDir: restored},
	)
	if err != nil {
		t.Fatalf("packUnpack: %v", err)
	}
	if res.HasCode {
		t.Fatalf("no clone → no code, got %+v", res)
	}
	if _, err := os.Stat(filepath.Join(restored, "s1", "conv.json")); err != nil {
		t.Fatalf("session not restored: %v", err)
	}
}

func trim(s string) string { return string(bytes.TrimSpace([]byte(s))) }

// acpxProcessLocal is the process-local state acpx 0.19.2 can leave in its
// session store when killed mid-turn — the session turn lock and the ensure lock
// with their guards, a guard-reclaim directory and an atomic-write temp dir — as
// Pack/Unpack report it (sorted; directories with a trailing "/").
var acpxProcessLocal = []string{
	"acpx-write-Ab12Cd/",
	"c59e.stream.lock",
	"c59e.stream.lock.guard",
	"c59e.stream.lock.guard.reclaim/",
	"ensure%3A8d6e.stream.lock",
	"ensure%3A8d6e.stream.lock.guard",
}

// writeAcpxSessionStore lays out an acpx session store holding a session record,
// its event log and the process-local leftovers of a worker killed mid-turn.
func writeAcpxSessionStore(t *testing.T, dir string) {
	t.Helper()
	files := map[string]string{
		"c59e.json":                            `{"schema":"acpx.session.v1"}`,
		"c59e.stream.ndjson":                   `{"seq":1}` + "\n",
		"acpx-write-Ab12Cd/record.json":        `{"schema":"acpx.session.v1"}`,
		"c59e.stream.lock.guard.reclaim/owner": `{"pid":293}`,
	}
	for _, name := range acpxProcessLocal {
		if !strings.HasSuffix(name, "/") {
			files[name] = `{"pid":293,"processIdentity":{"kind":"linux-proc","pidNamespace":"pid:[4026536839]"}}`
		}
	}
	for name, body := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// assertSessionStoreWithoutLocks checks that dir holds the session record and
// event log but none of the process-local entries.
func assertSessionStoreWithoutLocks(t *testing.T, dir string) {
	t.Helper()
	for _, name := range []string{"c59e.json", "c59e.stream.ndjson"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("session file %s not restored: %v", name, err)
		}
	}
	for _, name := range acpxProcessLocal {
		if _, err := os.Stat(filepath.Join(dir, strings.TrimSuffix(name, "/"))); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("process-local %s was restored (stat err %v); a lock from another Pod hangs `sessions ensure` (issue #1494)", name, err)
		}
	}
}

// TestPackDropsAcpxLocks: a snapshot taken while acpx still holds a turn must
// not carry the locks, and Pack reports what it left out (issue #1494). The
// archive is opened with the UNFILTERED codec so this proves Pack itself drops
// them, not just Unpack.
func TestPackDropsAcpxLocks(t *testing.T) {
	sessions := t.TempDir()
	writeAcpxSessionStore(t, sessions)
	var buf bytes.Buffer
	res, err := Pack(context.Background(), &buf, PackOptions{SessionsDir: sessions})
	if err != nil {
		t.Fatalf("Pack: %v", err)
	}
	if got := sortedCopy(res.DroppedLocks); !slices.Equal(got, acpxProcessLocal) {
		t.Errorf("DroppedLocks = %v, want %v", got, acpxProcessLocal)
	}

	gz, err := gzip.NewReader(&buf)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	restored := t.TempDir()
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			t.Fatalf("archive has no %s", sessionsTarName)
		}
		if err != nil {
			t.Fatal(err)
		}
		if hdr.Name == sessionsTarName {
			if err := sessionsnap.Unpack(tr, restored); err != nil {
				t.Fatalf("unfiltered unpack: %v", err)
			}
			break
		}
	}
	assertSessionStoreWithoutLocks(t, restored)

	// Pack only filters the archive: the live store keeps its locks.
	if _, err := os.Stat(filepath.Join(sessions, "c59e.stream.lock")); err != nil {
		t.Errorf("Pack touched the live session store: %v", err)
	}
}

// TestUnpackDropsAcpxLocksFromOlderSnapshot: snapshots written before Pack
// filtered locks still carry them; restoring one must heal it rather than hang
// the next `sessions ensure` (issue #1494).
func TestUnpackDropsAcpxLocksFromOlderSnapshot(t *testing.T) {
	sessions := t.TempDir()
	writeAcpxSessionStore(t, sessions)

	// Build the archive the way the pre-fix Pack did: unfiltered session tree.
	var sessBuf bytes.Buffer
	if _, err := sessionsnap.PackFiltered(sessions, &sessBuf, nil); err != nil {
		t.Fatal(err)
	}
	man, err := json.Marshal(Manifest{Version: manifestVersion})
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := writeTarFile(tw, ManifestFile, man); err != nil {
		t.Fatal(err)
	}
	if err := writeTarFile(tw, sessionsTarName, sessBuf.Bytes()); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}

	restored := t.TempDir()
	res, err := Unpack(context.Background(), &buf, UnpackOptions{SessionsDir: restored})
	if err != nil {
		t.Fatalf("Unpack: %v", err)
	}
	if got := sortedCopy(res.DroppedLocks); !slices.Equal(got, acpxProcessLocal) {
		t.Errorf("DroppedLocks = %v, want %v", got, acpxProcessLocal)
	}
	assertSessionStoreWithoutLocks(t, restored)
}

func sortedCopy(s []string) []string {
	c := slices.Clone(s)
	slices.Sort(c)
	return c
}
