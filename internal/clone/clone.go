// Package clone manages the per-issue git working copy under
// loops/REPO-NAME/issues/NNNN.
//
// Ensure guarantees the directory is a clean checkout of the configured
// head-branch: it clones when the directory is absent, and otherwise fetches,
// hard-resets to the remote head-branch and removes all untracked/ignored
// files, so every agent starts from a clean, known state (README "Clone
// lifecycle").
//
// SeedFromCache seeds a fresh per-issue dir from a previously-prepared local
// clone (the "clone cache") instead of pulling the full history from the
// forge for every new issue.
package clone

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/guettli/agentloop/internal/redact"
)

// Ensure makes dir a clean checkout of headBranch from repoURL. helperCmd is a
// git credential.helper value (see internal/gitcred); it is applied to the
// clone/fetch against the forge so a PRIVATE repo authenticates. Pass "" when
// the repo is public or credentials are configured elsewhere.
func Ensure(ctx context.Context, repoURL, headBranch, dir, helperCmd string) error {
	if headBranch == "" {
		return fmt.Errorf("headBranch must not be empty")
	}

	if isGitRepo(dir) {
		return refresh(ctx, headBranch, dir, helperCmd)
	}
	return freshClone(ctx, repoURL, headBranch, dir, helperCmd)
}

// CredArgs prepends `-c credential.helper=<helperCmd>` to a git invocation so an
// origin clone/fetch against a private forge authenticates without relying on
// the target dir's stored config (the clone-cache has none). An empty
// credential.helper reset is included first as defence against an inherited
// global helper. helperCmd "" leaves args unchanged.
func CredArgs(helperCmd string, args ...string) []string {
	if helperCmd == "" {
		return args
	}
	return append([]string{"-c", "credential.helper=", "-c", "credential.helper=" + helperCmd}, args...)
}

// SeedFromCache makes dir a clean checkout of headBranch by performing a
// local "git clone --local" from cacheDir, which must already be a clean
// clone of headBranch (use Ensure with cacheDir to keep it current). After
// the local clone the new dir's "origin" URL is rewritten to repoURL, so
// subsequent fetches and the agent's push go to the forge — not to the local
// cache. git's --local mode hard-links pack files when source and dest live
// on the same filesystem, so seeding is fast and disk-cheap compared to a
// fresh forge clone.
//
// If dir already exists as a git repo, behaves like Ensure: fetch + reset +
// clean. The cache is not consulted in that path because an incremental
// refresh from the forge is already cheap.
func SeedFromCache(ctx context.Context, repoURL, headBranch, cacheDir, dir, helperCmd string) error {
	if headBranch == "" {
		return fmt.Errorf("headBranch must not be empty")
	}
	if cacheDir == "" {
		return fmt.Errorf("cacheDir must not be empty")
	}
	if isGitRepo(dir) {
		return refresh(ctx, headBranch, dir, helperCmd)
	}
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
	// git clone refuses an existing destination directory even when empty,
	// and an empty dir means the previous attempt was aborted before the
	// clone finished — safe to remove.
	if err := os.Remove(dir); err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := git(ctx, "", "clone", "--local", "--branch", headBranch, "--", cacheDir, dir); err != nil {
		return err
	}
	return git(ctx, dir, "remote", "set-url", "origin", repoURL)
}

// Remove deletes the clone directory. Removing a missing directory is not an
// error. A re-trigger recreates the clone via Ensure's freshClone path.
func Remove(dir string) error {
	return os.RemoveAll(dir)
}

// HasCommit reports whether dir's object database contains sha as a commit.
// It runs `git rev-parse --verify --quiet <sha>^{commit}`: exit 0 means
// present, exit 1 (with --quiet swallowing the error message) means absent,
// any other non-zero exit (typically 128 for "not a git repository") is
// surfaced as an error. Used by the mirror-lag check to confirm the
// forge-reported branch head is actually in the clone after fetch (issue
// #449).
func HasCommit(ctx context.Context, dir, sha string) (bool, error) {
	if sha == "" {
		return false, fmt.Errorf("sha must not be empty")
	}
	cmd := exec.CommandContext(ctx, "git", "rev-parse", "--verify", "--quiet", sha+"^{commit}")
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err == nil {
		return true, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return false, nil
	}
	return false, fmt.Errorf("git rev-parse --verify --quiet %s^{commit}: %w\n%s", sha, err, strings.TrimSpace(string(out)))
}

func freshClone(ctx context.Context, repoURL, headBranch, dir, helperCmd string) error {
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
	return git(ctx, "", CredArgs(helperCmd, "clone", "--branch", headBranch, "--", repoURL, dir)...)
}

func refresh(ctx context.Context, headBranch, dir, helperCmd string) error {
	remote := "origin/" + headBranch
	steps := [][]string{
		CredArgs(helperCmd, "fetch", "--prune", "origin"),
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
		// freshClone passes the configured repoURL as a positional arg
		// ("git clone … -- <repoURL> <dir>"); redact userinfo on every arg
		// so a network/auth failure cannot leak a token through the wrapped
		// error.
		safe := make([]string, len(args))
		for i, a := range args {
			safe[i] = redact.URLCredentials(a)
		}
		return fmt.Errorf("git %s: %w\n%s", strings.Join(safe, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}
