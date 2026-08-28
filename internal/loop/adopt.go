package loop

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	forges "github.com/git-pkgs/forge"

	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/lock"
	"github.com/guettli/agentloop/internal/tracker"
)

// adoptWorkers re-attaches to worker agent runs the dispatcher knows about
// but whose per-issue lockfile is missing or points at a different worker.
// It is the first pass of every tick and the only pass that talks to the
// dispatcher without first reading a lockfile.
//
// Why this exists: when the leader Pod is replaced mid-tick (deploy / rollout
// / crash) the previous leader's worker Jobs keep running, but the new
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
			slog.InfoContext(ctx, "rewrote stale lock to live worker",
				"component", "adopt", "issue", n, "previous_match", existing.Match, "match", info.Match)
		} else {
			slog.InfoContext(ctx, "adopted live worker (no prior lock)",
				"component", "adopt", "issue", n, "match", info.Match)
		}
	}
	return nil
}

// adoptManualRestart is the stale *-in-process reaper. It reverts any
// *-in-process label to its matching InputLabel when the recorded lock is
// stale (no live worker) and the issue does not carry NeedSupervisor —
// covering two shapes of "stuck on the wrong label":
//
//   - **Legacy manual-restart**: an issue escalated by a pre-#662 fail()
//     preserved its *-in-process label alongside NeedSupervisor. Clearing
//     NeedSupervisor left the issue on *-in-process alone, which is an
//     in-flight marker rather than an actionable trigger, so start() would
//     never pick it up. Identified by the manualRestartPendingKey marker the
//     pre-#662 fail() armed. The current fail() reverts to InputLabel at
//     escalation time (issue #662) so no new escalations produce this state;
//     the branch remains here to drain issues that were escalated before the
//     rollout.
//
//   - **Crash-without-escalation**: a daemon crash between start()'s
//     SetLabels(InProcessLabel) and its lock.Write leaves the issue on
//     *-in-process with no lock and no run dir. finish() would then treat
//     it as "no run was found" and escalate — but nothing actually failed,
//     the run was never dispatched. Reverting to InputLabel lets start()
//     dispatch a fresh run on the next tick (issue #662).
//
// In both cases the label swap is logged loudly so a stuck-issue triage
// story does not have a silent transition in the middle of it. When the
// legacy marker is present the pass also bumps the session generation, on
// the assumption that the prior escalation was rooted in an unrecoverable
// acpx session (issue #36); the newer fail() bumps it inline, so
// crash-before-dispatch (no prior dispatch, no session to abandon) does
// not need the bump.
func (r *Runner) adoptManualRestart(ctx context.Context) error {
	byInProcess := map[string]*config.Prompt{}
	for _, p := range r.Repo.Prompts {
		byInProcess[p.InProcessLabel] = p
	}
	seen := map[int]bool{}
	var errs []error
	for label, prompt := range byInProcess {
		issues, err := r.Tracker.ListIssuesByLabel(ctx, label, false)
		if err != nil {
			if limited, reset, kind := tracker.IsRateLimitDetail(err); limited {
				r.noteForgeRateLimit("manual-restart", 0, fmt.Sprintf("list %q", label), reset, kind)
				return nil
			}
			errs = append(errs, fmt.Errorf("list %q: %w", label, err))
			continue
		}
		for _, issue := range issues {
			if seen[issue.Number] {
				continue
			}
			seen[issue.Number] = true
			if err := r.adoptManualRestartOne(ctx, prompt, issue); err != nil {
				if limited, reset, kind := tracker.IsRateLimitDetail(err); limited {
					r.noteForgeRateLimit("manual-restart", issue.Number, "adopt manual restart", reset, kind)
					return nil
				}
				errs = append(errs, fmt.Errorf("issue %d: %w", issue.Number, err))
			}
		}
	}
	return errors.Join(errs...)
}

func (r *Runner) adoptManualRestartOne(ctx context.Context, p *config.Prompt, issue forges.Issue) error {
	// A still-escalated issue is not a manual-restart candidate; the
	// supervisor has not signalled "retry" yet.
	if hasLabel(issue, SupervisorLabel) {
		return nil
	}
	// A live lock means an agent is still running for this issue. Leave it
	// to finish()/watchdog/reconcile.
	if _, live, err := r.isHeldLive(r.lockPath(issue.Number)); err != nil {
		return err
	} else if live {
		return nil
	}
	st := r.store(issue.Number)
	_, hasMarker, err := st.Get(manualRestartPendingKey)
	if err != nil {
		return err
	}
	// Without the legacy marker, only reap when there is no recorded run
	// dir — that is the crash-before-dispatch shape. If a run dir exists,
	// finish() owns the outcome-processing path (advance on success,
	// escalate on failure) and must run unimpeded.
	_, hasRunDir, err := st.LatestRunDir()
	if err != nil {
		return err
	}
	if !hasMarker && hasRunDir {
		return nil
	}
	if hasMarker {
		if err := r.bumpSessionGen(issue.Number); err != nil {
			return err
		}
	}
	if err := r.Tracker.SetLabels(ctx, issue.Number, withLoopLabel(issue, p.InputLabel)); err != nil {
		return err
	}
	if hasMarker {
		if err := st.Delete(manualRestartPendingKey); err != nil {
			return err
		}
	}
	var note string
	if hasMarker {
		note = fmt.Sprintf(
			"agentloop: `NeedSupervisor` was cleared; restoring `%s` so a fresh agent run is dispatched on the next tick. "+
				"A brand-new acpx session is started (the previous one is abandoned), so a stuck session is not resumed again.",
			p.InputLabel)
	} else {
		note = fmt.Sprintf(
			"agentloop: found `%s` with no live agent and no recorded run — a daemon crash between labeling and dispatch is the usual cause. "+
				"Restoring `%s` so start() dispatches a fresh run on the next tick.",
			p.InProcessLabel, p.InputLabel)
	}
	if err := r.postRunStatus(issue.Number, runStatusSigOrphan, note); err != nil {
		return err
	}
	slog.InfoContext(ctx, "reaped stale in-process label",
		"component", "manual-restart", "issue", issue.Number,
		"from", p.InProcessLabel, "to", p.InputLabel,
		"marker", hasMarker, "run_dir", hasRunDir)
	r.refreshAndSummarize(ctx, issue.Number)
	return nil
}
