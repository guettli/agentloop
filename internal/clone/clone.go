// Package clone manages the per-issue git working copy under
// loops/REPO-NAME/issues/NNNN.
//
// Ensure guarantees the directory is a clean checkout of the configured
// head-branch: it clones when the directory is absent, and otherwise fetches,
// hard-resets to the remote head-branch and removes all untracked/ignored
// files, so every agent starts from a clean, known state (README "Clone
// lifecycle").
package clone

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Ensure makes dir a clean checkout of headBranch from repoURL.
func Ensure(ctx context.Context, repoURL, headBranch, dir string) error {
	if headBranch == "" {
		return fmt.Errorf("headBranch must not be empty")
	}

	if isGitRepo(dir) {
		return refresh(ctx, headBranch, dir)
	}
	return freshClone(ctx, repoURL, headBranch, dir)
}

// Remove deletes the clone directory. Removing a missing directory is not an
// error. A re-trigger recreates the clone via Ensure's freshClone path.
func Remove(dir string) error {
	return os.RemoveAll(dir)
}

func freshClone(ctx context.Context, repoURL, headBranch, dir string) error {
	empty, err := dirEmptyOrMissing(dir)
	if err != nil {
		return err
	}
	if !empty {
		return fmt.Errorf("clone target %s exists and is not a git repository", dir)
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return err
	}
	return git(ctx, "", "clone", "--branch", headBranch, "--", repoURL, dir)
}

func refresh(ctx context.Context, headBranch, dir string) error {
	remote := "origin/" + headBranch
	steps := [][]string{
		{"fetch", "--prune", "origin"},
		{"checkout", "-B", headBranch, remote},
		{"reset", "--hard", remote},
		{"clean", "-fdx"},
	}
	for _, args := range steps {
		if err := git(ctx, dir, args...); err != nil {
			return err
		}
	}
	return nil
}

func isGitRepo(dir string) bool {
	info, err := os.Stat(filepath.Join(dir, ".git"))
	if err != nil {
		return false
	}
	// .git is a directory in a normal clone, or a file in a worktree.
	return info.IsDir() || info.Mode().IsRegular()
}

func dirEmptyOrMissing(dir string) (bool, error) {
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return len(entries) == 0, nil
}

func git(ctx context.Context, dir string, args ...string) error {
	cmd := exec.CommandContext(ctx, "git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("git %s: %w\n%s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}
