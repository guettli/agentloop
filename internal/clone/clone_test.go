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

	if err := Ensure(context.Background(), origin, "main", dir, ""); err != nil {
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

	if err := Ensure(ctx, origin, "main", dir, ""); err != nil {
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

	if err := Ensure(ctx, origin, "main", dir, ""); err != nil {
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
	err := Ensure(context.Background(), "ignored", "main", dir, "")
	if err == nil {
		t.Fatal("expected error for non-empty non-repo dir")
	}
}

func TestSeedFromCache(t *testing.T) {
	origin := initOrigin(t)
	cache := filepath.Join(t.TempDir(), "clone-cache")
	ctx := context.Background()

	// Prime the cache from origin (same shape as the Runner does once per
	// tick before seeding).
	if err := Ensure(ctx, origin, "main", cache, ""); err != nil {
		t.Fatalf("Ensure cache: %v", err)
	}

	dir := filepath.Join(t.TempDir(), "issues", "1234")
	if err := SeedFromCache(ctx, origin, "main", cache, dir, ""); err != nil {
		t.Fatalf("SeedFromCache: %v", err)
	}

	// Tracked file was copied via the local clone.
	if _, err := os.Stat(filepath.Join(dir, "README.md")); err != nil {
		t.Fatalf("seeded file missing: %v", err)
	}

	// origin URL must point at the forge (repoURL), not the local cache, so
	// the agent's push and subsequent fetches go upstream.
	remote := gitOutput(t, dir, "remote", "get-url", "origin")
	if remote != origin {
		t.Fatalf("origin URL = %q, want %q", remote, origin)
	}

	// HEAD must be on headBranch.
	head := gitOutput(t, dir, "rev-parse", "--abbrev-ref", "HEAD")
	if head != "main" {
		t.Fatalf("HEAD branch = %q, want main", head)
	}
}

// TestSeedFromCacheDoesNotTouchRepoURL verifies the network/forge URL is
// never consulted on the per-issue seed: SeedFromCache succeeds even when
// repoURL points at a directory that doesn't exist, as long as cacheDir is
// already populated. This is what makes the cache worth having.
func TestSeedFromCacheDoesNotTouchRepoURL(t *testing.T) {
	origin := initOrigin(t)
	cache := filepath.Join(t.TempDir(), "clone-cache")
	ctx := context.Background()

	if err := Ensure(ctx, origin, "main", cache, ""); err != nil {
		t.Fatalf("Ensure cache: %v", err)
	}

	bogusRepoURL := filepath.Join(t.TempDir(), "does-not-exist")
	dir := filepath.Join(t.TempDir(), "issues", "1234")
	if err := SeedFromCache(ctx, bogusRepoURL, "main", cache, dir, ""); err != nil {
		t.Fatalf("SeedFromCache must not contact repoURL: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "README.md")); err != nil {
		t.Fatalf("seeded file missing: %v", err)
	}
	// origin gets rewritten to bogusRepoURL; that's fine — the point of this
	// test is that the seed step itself never tried to read it.
}

// TestEnsureRewritesStaleOriginURL ensures that a config migration (the
// repoURL changes between ticks, e.g. forge swap from Codeberg to Gitea)
// causes the existing clone's "origin" to be rewritten on the next Ensure,
// rather than silently fetching from the obsolete URL (issue #453).
func TestEnsureRewritesStaleOriginURL(t *testing.T) {
	oldOrigin := initOrigin(t)
	newOrigin := initOrigin(t)
	dir := filepath.Join(t.TempDir(), "1234")
	ctx := context.Background()

	if err := Ensure(ctx, oldOrigin, "main", dir, ""); err != nil {
		t.Fatalf("initial Ensure: %v", err)
	}

	if err := Ensure(ctx, newOrigin, "main", dir, ""); err != nil {
		t.Fatalf("Ensure after URL migration: %v", err)
	}

	remote := gitOutput(t, dir, "remote", "get-url", "origin")
	if remote != newOrigin {
		t.Fatalf("origin URL = %q, want %q", remote, newOrigin)
	}
}

// TestSeedFromCacheRewritesStaleOriginURL is the SeedFromCache counterpart
// of TestEnsureRewritesStaleOriginURL: on an existing per-issue clone, the
// configured repoURL must be propagated to "origin" so the agent's push
// targets the new forge (issue #453).
func TestSeedFromCacheRewritesStaleOriginURL(t *testing.T) {
	oldOrigin := initOrigin(t)
	newOrigin := initOrigin(t)
	cache := filepath.Join(t.TempDir(), "clone-cache")
	ctx := context.Background()

	if err := Ensure(ctx, oldOrigin, "main", cache, ""); err != nil {
		t.Fatalf("Ensure cache: %v", err)
	}

	dir := filepath.Join(t.TempDir(), "1234")
	if err := SeedFromCache(ctx, oldOrigin, "main", cache, dir, ""); err != nil {
		t.Fatalf("SeedFromCache (initial): %v", err)
	}

	if err := SeedFromCache(ctx, newOrigin, "main", cache, dir, ""); err != nil {
		t.Fatalf("SeedFromCache after URL migration: %v", err)
	}

	remote := gitOutput(t, dir, "remote", "get-url", "origin")
	if remote != newOrigin {
		t.Fatalf("origin URL = %q, want %q", remote, newOrigin)
	}
}

// TestSeedFromCacheRefreshesExistingClone ensures the existing-dir path
// behaves like Ensure (fetch + reset from the forge), so a clone that's
// already on disk still picks up upstream changes.
func TestSeedFromCacheRefreshesExistingClone(t *testing.T) {
	origin := initOrigin(t)
	cache := filepath.Join(t.TempDir(), "clone-cache")
	ctx := context.Background()

	if err := Ensure(ctx, origin, "main", cache, ""); err != nil {
		t.Fatalf("Ensure cache: %v", err)
	}

	dir := filepath.Join(t.TempDir(), "1234")
	if err := SeedFromCache(ctx, origin, "main", cache, dir, ""); err != nil {
		t.Fatalf("SeedFromCache (initial): %v", err)
	}

	// Dirty the working copy.
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("tampered\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	untracked := filepath.Join(dir, "junk.txt")
	if err := os.WriteFile(untracked, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := SeedFromCache(ctx, origin, "main", cache, dir, ""); err != nil {
		t.Fatalf("SeedFromCache (refresh): %v", err)
	}

	got, err := os.ReadFile(filepath.Join(dir, "README.md"))
	if err != nil || string(got) != "hello\n" {
		t.Fatalf("tracked file not restored: %q (%v)", got, err)
	}
	if _, err := os.Stat(untracked); !os.IsNotExist(err) {
		t.Fatalf("untracked file not removed (err=%v)", err)
	}
}

func gitOutput(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	s := string(out)
	for len(s) > 0 && (s[len(s)-1] == '\n' || s[len(s)-1] == '\r') {
		s = s[:len(s)-1]
	}
	return s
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

func TestHasCommitPresent(t *testing.T) {
	origin := initOrigin(t)
	sha := gitOutput(t, origin, "rev-parse", "HEAD")

	ok, err := HasCommit(context.Background(), origin, sha)
	if err != nil {
		t.Fatalf("HasCommit: %v", err)
	}
	if !ok {
		t.Fatalf("HasCommit(%s) = false; want true", sha)
	}
}

func TestHasCommitAbsent(t *testing.T) {
	origin := initOrigin(t)
	// A well-formed SHA that is not in the repo's object database.
	bogus := "0123456789012345678901234567890123456789"

	ok, err := HasCommit(context.Background(), origin, bogus)
	if err != nil {
		t.Fatalf("HasCommit: %v", err)
	}
	if ok {
		t.Fatalf("HasCommit(%s) = true; want false", bogus)
	}
}

func TestHasCommitNotARepo(t *testing.T) {
	dir := t.TempDir()
	_, err := HasCommit(context.Background(), dir, "0123456789012345678901234567890123456789")
	if err == nil {
		t.Fatal("expected error for non-repo directory")
	}
}

func TestHasCommitEmptySHA(t *testing.T) {
	origin := initOrigin(t)
	_, err := HasCommit(context.Background(), origin, "")
	if err == nil {
		t.Fatal("expected error for empty sha")
	}
}

func TestCredArgs(t *testing.T) {
	// No helper: args unchanged.
	got := CredArgs("", "fetch", "--prune", "origin")
	if len(got) != 3 || got[0] != "fetch" {
		t.Fatalf("empty helper changed args: %v", got)
	}
	// With a helper: prepend a reset + the helper before the git subcommand.
	h := "!'/usr/local/bin/agentloop' git-credential"
	got = CredArgs(h, "fetch", "--prune", "origin")
	want := []string{"-c", "credential.helper=", "-c", "credential.helper=" + h, "fetch", "--prune", "origin"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("arg %d: got %q want %q", i, got[i], want[i])
		}
	}
}
