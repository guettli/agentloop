package clone

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestActivatePreCommitNoConfigIsNoop(t *testing.T) {
	origin := initOrigin(t)
	dir := filepath.Join(t.TempDir(), "clone")
	ctx := context.Background()

	if err := Ensure(ctx, origin, "main", dir, ""); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	// No .pre-commit-config.yaml in the origin, so this must succeed without
	// even invoking pre-commit (and without writing a hook).
	if err := ActivatePreCommit(ctx, dir); err != nil {
		t.Fatalf("ActivatePreCommit: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".git", "hooks", "pre-commit")); !os.IsNotExist(err) {
		t.Fatalf("pre-commit hook installed without config (err=%v)", err)
	}
}

func TestActivatePreCommitInstallsHook(t *testing.T) {
	if _, err := exec.LookPath("pre-commit"); err != nil {
		t.Skip("pre-commit binary not on PATH")
	}

	origin := filepath.Join(t.TempDir(), "origin")
	mustGit(t, "", "init", "-b", "main", origin)
	cfg := "repos: []\n"
	if err := os.WriteFile(filepath.Join(origin, ".pre-commit-config.yaml"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, origin, "add", ".")
	mustGit(t, origin, "-c", "user.email=t@example.com", "-c", "user.name=test", "commit", "-m", "init")

	dir := filepath.Join(t.TempDir(), "clone")
	ctx := context.Background()
	if err := Ensure(ctx, origin, "main", dir, ""); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if err := ActivatePreCommit(ctx, dir); err != nil {
		t.Fatalf("ActivatePreCommit: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".git", "hooks", "pre-commit")); err != nil {
		t.Fatalf("pre-commit hook not installed: %v", err)
	}
}
