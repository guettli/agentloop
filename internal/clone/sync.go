// SyncBranch refreshes the local branch in dir with upstream changes before an
// acpx session is resumed. It wraps github.com/guettli/sync-branch/sync.Sync:
// fetch origin, fast-forward / merge origin/<current-branch>, then merge in the
// repository's base branch (typically origin/main).
//
// Resumed sessions (process-crash restart and CI-fix relaunch) keep working on
// the agent's existing branch, so without a sync they can diverge from main
// while the agent was paused — the resumed agent would then re-fix code that
// has already moved on, or its push would race with newer commits. Sync is run
// from Go rather than from the prompt so the guarantee is independent of the
// agent obeying instructions.
//
// sync.Sync uses os.Chdir internally, which is a process-wide side effect. A
// package-level mutex serialises calls so concurrent per-loop goroutines in the
// same tick cannot chdir each other into the wrong directory.
package clone

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"sync"

	syncbranch "github.com/guettli/sync-branch/sync"
)

var syncMu sync.Mutex

// SyncBranch fetches origin and merges origin/<branch> and origin/<base-branch>
// into the current branch in dir. ctx is accepted for signature symmetry with
// the other clone helpers; the upstream library uses its own 30s timeout
// internally and does not observe a caller context.
func SyncBranch(_ context.Context, dir string) error {
	if dir == "" {
		return fmt.Errorf("clone.SyncBranch: empty dir")
	}
	syncMu.Lock()
	defer syncMu.Unlock()
	return syncbranch.Sync(dir)
}

// HasUnmergedPaths reports whether dir's working tree currently contains any
// paths marked as unmerged by `git status --porcelain` — the canonical signal
// that a `git merge` left conflict markers behind. Used to classify a
// SyncBranch failure: a network or fetch error leaves no unmerged paths, but
// a real conflict with the base branch does. The upstream sync-branch library
// returns the same fmt.Errorf shape for both cases, so we ask the repo
// instead of substring-matching the error.
func HasUnmergedPaths(dir string) (bool, error) {
	if dir == "" {
		return false, fmt.Errorf("clone.HasUnmergedPaths: empty dir")
	}
	cmd := exec.Command("git", "status", "--porcelain")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return false, fmt.Errorf("git status in %s: %w", dir, err)
	}
	for _, line := range strings.Split(string(out), "\n") {
		if len(line) < 2 {
			continue
		}
		// Porcelain v1 conflict states: any of DD, AU, UD, UA, DU, AA, UU.
		// Equivalently: a 'U' appears in either of the first two columns.
		if line[0] == 'U' || line[1] == 'U' || (line[0] == 'A' && line[1] == 'A') || (line[0] == 'D' && line[1] == 'D') {
			return true, nil
		}
	}
	return false, nil
}

// AbortMerge runs `git merge --abort` in dir, leaving the working tree clean
// after a half-finished merge (typically a SyncBranch failure caused by a
// conflict with the base branch). Returns nil when no merge is in progress —
// `git merge --abort` exits non-zero in that case, but the caller's intent is
// "leave the tree clean", which is already the case.
func AbortMerge(ctx context.Context, dir string) error {
	if dir == "" {
		return fmt.Errorf("clone.AbortMerge: empty dir")
	}
	unmerged, err := HasUnmergedPaths(dir)
	if err != nil {
		return err
	}
	if !unmerged {
		return nil
	}
	cmd := exec.CommandContext(ctx, "git", "merge", "--abort")
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("git merge --abort in %s: %w\n%s", dir, err, strings.TrimSpace(string(out)))
	}
	return nil
}
