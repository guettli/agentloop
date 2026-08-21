package runstore

import (
	"fmt"
	"path"
	"path/filepath"
	"strconv"
	"strings"
)

// RunRef identifies a single run on the wire. Its keyspace mirrors the leader's
// run directory — <loop>/issues/<N>.meta/run-<ts> — so the gRPC server can map a
// RunRef back onto the leader's PVC and key commits by it. The per-issue run
// artifacts live under the issue's ".meta" sibling of the clone (metaDir), not
// under the clone directory itself, so the issue path segment carries a ".meta"
// suffix; Issue holds the bare number.
type RunRef struct {
	// Loop is the loop (repository slug) the run belongs to.
	Loop string
	// Issue is the issue number.
	Issue int
	// RunTS is the run timestamp component, i.e. the run directory basename
	// without the "run-" prefix (e.g. "20260820T203915.647177841Z").
	RunTS string
}

// metaSuffix is the directory-name suffix the loop appends to an issue's run
// artifacts directory (metaDir = <issues>/<N>.meta), distinguishing it from the
// clone at <issues>/<N>.
const metaSuffix = ".meta"

// Path returns the RunRef's relative run-directory path,
// <loop>/issues/<N>.meta/run-<ts>, using forward slashes. The gRPC server joins
// it onto its PVC base to recover the on-disk run directory.
func (r RunRef) Path() string {
	return path.Join(r.Loop, "issues", strconv.Itoa(r.Issue)+metaSuffix, "run-"+r.RunTS)
}

// ParseRunDir recovers a RunRef from an absolute run directory by reading its
// trailing <loop>/issues/<N>.meta/run-<ts> components, so it works regardless of
// the PVC mount prefix. The gRPC client uses it to turn the runDir the RunStore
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
		issueSeg, ok := strings.CutSuffix(parts[i+1], metaSuffix)
		if !ok {
			return RunRef{}, fmt.Errorf("runstore: run dir %q: issue segment %q missing %q suffix", runDir, parts[i+1], metaSuffix)
		}
		issue, err := strconv.Atoi(issueSeg)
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
