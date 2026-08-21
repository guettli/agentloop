package runstore

import (
	"fmt"
	"path"
	"path/filepath"
	"strconv"
	"strings"
)

// RunRef identifies a single run on the wire. Its keyspace mirrors the leader's
// run directory — <loop>/issues/<N>/run-<ts> — so the gRPC server can map a
// RunRef back onto the leader's PVC and key commits by it.
type RunRef struct {
	// Loop is the loop (repository slug) the run belongs to.
	Loop string
	// Issue is the issue number.
	Issue int
	// RunTS is the run timestamp component, i.e. the run directory basename
	// without the "run-" prefix (e.g. "20260820T203915.647177841Z").
	RunTS string
}

// Path returns the RunRef's relative run-directory path,
// <loop>/issues/<N>/run-<ts>, using forward slashes. The gRPC server joins it
// onto its PVC base to recover the on-disk run directory.
func (r RunRef) Path() string {
	return path.Join(r.Loop, "issues", strconv.Itoa(r.Issue), "run-"+r.RunTS)
}

// ParseRunDir recovers a RunRef from an absolute run directory by reading its
// trailing <loop>/issues/<N>/run-<ts> components, so it works regardless of the
// PVC mount prefix. The gRPC client uses it to turn the runDir the RunStore
// interface is called with into a RunRef for the wire.
func ParseRunDir(runDir string) (RunRef, error) {
	parts := strings.Split(filepath.ToSlash(filepath.Clean(runDir)), "/")
	// Find the "issues" segment from the right; loop precedes it, the issue
	// number and run-<ts> directory follow.
	for i := len(parts) - 1; i >= 1; i-- {
		if parts[i] != "issues" {
			continue
		}
		if i+2 >= len(parts) {
			break
		}
		loop := parts[i-1]
		issue, err := strconv.Atoi(parts[i+1])
		if err != nil {
			return RunRef{}, fmt.Errorf("runstore: run dir %q: issue segment %q not a number: %w", runDir, parts[i+1], err)
		}
		runSeg := parts[i+2]
		if !strings.HasPrefix(runSeg, "run-") {
			return RunRef{}, fmt.Errorf("runstore: run dir %q: %q missing run- prefix", runDir, runSeg)
		}
		if loop == "" {
			return RunRef{}, fmt.Errorf("runstore: run dir %q: empty loop segment", runDir)
		}
		return RunRef{Loop: loop, Issue: issue, RunTS: strings.TrimPrefix(runSeg, "run-")}, nil
	}
	return RunRef{}, fmt.Errorf("runstore: run dir %q does not match <loop>/issues/<n>/run-<ts>", runDir)
}
