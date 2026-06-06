package clone

import (
	"context"
	"os"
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

	if err := Ensure(ctx, origin, "main", dir); err != nil {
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
