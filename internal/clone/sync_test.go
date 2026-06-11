package clone

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// TestSyncBranchPullsNewCommitFromOrigin verifies SyncBranch fast-forwards the
// local branch when origin has advanced. The test stays offline by exercising
// only the "merge origin/<branch>" step: the branch name does not look like a
// PR branch, so the base-branch lookup (which would call the forge API) is
// skipped because the local branch is on the same name as the base.
func TestSyncBranchPullsNewCommitFromOrigin(t *testing.T) {
	origin := initOrigin(t)
	dir := filepath.Join(t.TempDir(), "clone")
	ctx := context.Background()

	if err := Ensure(ctx, origin, "main", dir, ""); err != nil {
		t.Fatalf("Ensure: %v", err)
	}

	// Advance origin/main with a new commit.
	if err := os.WriteFile(filepath.Join(origin, "new.txt"), []byte("y\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, origin, "add", ".")
	mustGit(t, origin, "-c", "user.email=t@example.com", "-c", "user.name=test",
		"commit", "-m", "second")

	if err := SyncBranch(ctx, dir); err != nil {
		t.Fatalf("SyncBranch: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "new.txt")); err != nil {
		t.Fatalf("local clone was not advanced to the new origin commit: %v", err)
	}
}

// TestSyncBranchEmptyDirErrors guards the caller mistake of passing an empty
// dir, which would otherwise let sync.Sync chdir nowhere (a process-wide
// side-effect we want to avoid in agentloop).
func TestSyncBranchEmptyDirErrors(t *testing.T) {
	if err := SyncBranch(context.Background(), ""); err == nil {
		t.Fatal("expected error for empty dir")
	}
}

// TestHasUnmergedPathsClean confirms a clean working tree reports no unmerged
// paths — the baseline used by the loop to classify a sync failure as
// transient (no conflict to resolve) rather than a real merge conflict.
func TestHasUnmergedPathsClean(t *testing.T) {
	origin := initOrigin(t)
	dir := filepath.Join(t.TempDir(), "clone")
	if err := Ensure(context.Background(), origin, "main", dir, ""); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	unmerged, err := HasUnmergedPaths(dir)
	if err != nil {
		t.Fatalf("HasUnmergedPaths: %v", err)
	}
	if unmerged {
		t.Fatal("clean working tree must not report unmerged paths")
	}
}

// TestHasUnmergedPathsAfterConflict creates a real merge conflict (two
// divergent edits to the same file on two branches) and asserts the helper
// detects it. AbortMerge then cleans up so the working tree returns to clean.
func TestHasUnmergedPathsAfterConflict(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "repo")
	mustGit(t, "", "init", "-b", "main", dir)
	if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, dir, "add", ".")
	mustGit(t, dir, "-c", "user.email=t@e.com", "-c", "user.name=t", "commit", "-m", "base")
	mustGit(t, dir, "checkout", "-b", "feature")
	if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte("feature\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, dir, "add", ".")
	mustGit(t, dir, "-c", "user.email=t@e.com", "-c", "user.name=t", "commit", "-m", "feature")
	mustGit(t, dir, "checkout", "main")
	if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte("main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, dir, "add", ".")
	mustGit(t, dir, "-c", "user.email=t@e.com", "-c", "user.name=t", "commit", "-m", "main-2")
	mustGit(t, dir, "checkout", "feature")

	// Attempt the merge; expect non-zero exit and unmerged paths in the tree.
	mergeCmd := exec.Command("git", "-c", "user.email=t@e.com", "-c", "user.name=t", "merge", "main")
	mergeCmd.Dir = dir
	if err := mergeCmd.Run(); err == nil {
		t.Fatal("expected the merge to fail with a conflict")
	}
	unmerged, err := HasUnmergedPaths(dir)
	if err != nil {
		t.Fatalf("HasUnmergedPaths: %v", err)
	}
	if !unmerged {
		t.Fatal("expected unmerged paths after a failing merge")
	}

	if err := AbortMerge(context.Background(), dir); err != nil {
		t.Fatalf("AbortMerge: %v", err)
	}
	unmerged, err = HasUnmergedPaths(dir)
	if err != nil {
		t.Fatalf("HasUnmergedPaths after abort: %v", err)
	}
	if unmerged {
		t.Fatal("AbortMerge should leave the working tree clean")
	}
}

// TestAbortMergeNoMergeInProgress: calling AbortMerge on a clean tree is a
// no-op, not an error — callers ("leave the tree clean") should not have to
// branch on whether a half-merge exists.
func TestAbortMergeNoMergeInProgress(t *testing.T) {
	origin := initOrigin(t)
	dir := filepath.Join(t.TempDir(), "clone")
	if err := Ensure(context.Background(), origin, "main", dir, ""); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if err := AbortMerge(context.Background(), dir); err != nil {
		t.Fatalf("AbortMerge on clean tree: %v", err)
	}
}
