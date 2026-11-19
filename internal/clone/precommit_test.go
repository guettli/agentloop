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
	if _, err := lookupHookRunner(); err != nil {
		t.Skip("no hook runner (prek/pre-commit) on PATH")
	}
	// A global core.hooksPath (the dotfiles setup, which ensure-env.sh works
	// around) makes both prek and pre-commit "cowardly refuse" to install.
	// Isolate git config so the test exercises the code under test, not the
	// developer's ambient git configuration.
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)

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

func TestActivatePreCommitInstallsHookForPrekToml(t *testing.T) {
	if _, err := exec.LookPath("prek"); err != nil {
		t.Skip("prek not on PATH")
	}
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)

	origin := filepath.Join(t.TempDir(), "origin")
	mustGit(t, "", "init", "-b", "main", origin)
	if err := os.WriteFile(filepath.Join(origin, "prek.toml"), []byte("repos = []\n"), 0o644); err != nil {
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

func TestFindFilePrefersFirstName(t *testing.T) {
	dir := t.TempDir()
	if got, err := findFile(dir, preCommitConfigFiles); err != nil || got != "" {
		t.Fatalf("empty dir: got %q, %v", got, err)
	}
	for _, name := range []string{".pre-commit-config.yaml", "prek.toml"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := findFile(dir, preCommitConfigFiles); err != nil || got != "prek.toml" {
		t.Fatalf("got %q, %v; want prek.toml", got, err)
	}
}
