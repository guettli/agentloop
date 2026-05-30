package clone

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// initOrigin creates a non-bare git repo with one commit on branch main and
// returns its path (usable as a clone/fetch source via file path).
func initOrigin(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "origin")
	mustGit(t, "", "init", "-b", "main", dir)
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, dir, "add", ".")
	mustGit(t, dir, "-c", "user.email=t@example.com", "-c", "user.name=test", "commit", "-m", "init")
	return dir
}

func mustGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func TestEnsureFreshClone(t *testing.T) {
	origin := initOrigin(t)
	dir := filepath.Join(t.TempDir(), "issues", "1234")

	if err := Ensure(context.Background(), origin, "main", dir); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "README.md")); err != nil {
		t.Fatalf("cloned file missing: %v", err)
	}
}

func TestEnsureCleansDirtyClone(t *testing.T) {
	origin := initOrigin(t)
	dir := filepath.Join(t.TempDir(), "1234")
	ctx := context.Background()

	if err := Ensure(ctx, origin, "main", dir); err != nil {
		t.Fatalf("initial Ensure: %v", err)
	}

	// Dirty the working copy: modify a tracked file and add an untracked one.
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("tampered\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	untracked := filepath.Join(dir, "junk.txt")
	if err := os.WriteFile(untracked, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := Ensure(ctx, origin, "main", dir); err != nil {
		t.Fatalf("second Ensure: %v", err)
	}

	got, err := os.ReadFile(filepath.Join(dir, "README.md"))
	if err != nil || string(got) != "hello\n" {
		t.Fatalf("tracked file not restored: %q (%v)", got, err)
	}
	if _, err := os.Stat(untracked); !os.IsNotExist(err) {
		t.Fatalf("untracked file not removed (err=%v)", err)
	}
}

func TestEnsureNonEmptyNonRepoFails(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "stray"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := Ensure(context.Background(), "ignored", "main", dir)
	if err == nil {
		t.Fatal("expected error for non-empty non-repo dir")
	}
}

func TestRemove(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "clone")
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sub", "f"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Remove(dir); err != nil {
		t.Fatalf("Remove present: %v", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("dir still exists after Remove (err=%v)", err)
	}
	// Removing a missing directory is not an error.
	if err := Remove(dir); err != nil {
		t.Fatalf("Remove missing: %v", err)
	}
}
