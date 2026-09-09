package envsnap

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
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
	return res, Unpack(context.Background(), &buf, unpackOpt)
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

	if err := Unpack(context.Background(), &buf, UnpackOptions{SessionsDir: restoredSessions, CloneDir: fresh}); err != nil {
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

	if err := Unpack(context.Background(), &buf, UnpackOptions{CloneDir: fresh}); err != nil {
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

	err := Unpack(context.Background(), &buf, UnpackOptions{SessionsDir: restoredSessions, CloneDir: fresh})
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
	if err := Unpack(context.Background(), &buf, UnpackOptions{SessionsDir: restoredSessions, CloneDir: fresh}); err != nil {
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
