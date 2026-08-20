package runstore

import (
	"fmt"
	"path"
	"time"
)

// runTimeLayout is the timestamp layout meta.Store.CreateRun uses for a run
// directory name: "run-" + UTC.Format(layout) + "Z".
const runTimeLayout = "20060102T150405.000000000"

// RunRef identifies a single run on the wire. Its keyspace mirrors today's run
// directory — <loop>/issues/<N>/run-<ts> — so the gRPC backend can map a RunRef
// to the leader's run directory and key idempotent commits (ReportResult) by
// it: re-delivery of the same RunRef is a no-op, never a double-append.
type RunRef struct {
	// Loop is the loop (repository slug) the run belongs to.
	Loop string
	// Issue is the issue number.
	Issue int
	// RunTS is the run timestamp component, i.e. the run directory basename
	// without the "run-" prefix (e.g. "20260820T203915.647177841Z").
	RunTS string
}

// RunStamp formats t the way meta.Store.CreateRun names a run directory's
// timestamp component (without the "run-" prefix).
func RunStamp(t time.Time) string {
	return t.UTC().Format(runTimeLayout) + "Z"
}

// Path returns the RunRef's relative run-directory path,
// <loop>/issues/<N>/run-<ts>, using forward slashes. It is the on-disk suffix
// the gRPC leader joins onto its PVC root.
func (r RunRef) Path() string {
	return path.Join(r.Loop, "issues", fmt.Sprintf("%d", r.Issue), "run-"+r.RunTS)
}

// String renders the RunRef for logs.
func (r RunRef) String() string { return r.Path() }
