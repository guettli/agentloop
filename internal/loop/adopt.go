package loop

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"

	"github.com/guettli/agentloop/internal/lock"
)

// adoptWorkers re-attaches to worker agent runs the dispatcher knows about
// but whose per-issue lockfile is missing or points at a different worker.
// It is the first pass of every tick and the only pass that talks to the
// dispatcher without first reading a lockfile.
//
// Why this exists: when the leader Pod is replaced mid-tick (deploy / keel
// roll / crash) the previous leader's worker Jobs keep running, but the new
// leader inherits an inconsistent on-disk state — either no lockfile at all
// (the previous leader died between start()'s Job-create and lock.Write
// calls), or a lockfile whose Match no longer points at the live Job. The
// subsequent reconcile / finish passes only consult the lockfile, so without
// adoption they see "no live lock" and escalate the issue to NeedSupervisor
// while the worker is in fact still running (issue #222).
//
// Adoption is idempotent: if the lockfile already matches the dispatcher's
// view, nothing changes. We deliberately do NOT touch issues whose Job has
// terminated — finish()'s existing isHeldLive → finishOne path (which now
// classifies infra failures via the dispatcher's Classify) handles those
// correctly once the lockfile is consistent.
func (r *Runner) adoptWorkers(ctx context.Context) error {
	live, err := r.dispatcher().Adopt(ctx)
	if err != nil {
		return err
	}
	for n, info := range live {
		path := r.lockPath(n)
		existing, ok, _ := lock.Read(path)
		if ok && existing.Match == info.Match {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return fmt.Errorf("issue %d: prepare lock dir: %w", n, err)
		}
		if err := lock.Write(path, info); err != nil {
			return fmt.Errorf("issue %d: write adopted lock: %w", n, err)
		}
		if ok {
			log.Printf("adopt: issue %d: rewrote stale lock (was %q) to live worker %q",
				n, existing.Match, info.Match)
		} else {
			log.Printf("adopt: issue %d: adopted live worker %q (no prior lock)",
				n, info.Match)
		}
	}
	return nil
}
