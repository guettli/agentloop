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
