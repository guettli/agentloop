package loop

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"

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

// adoptManualRestart routes issues whose NeedSupervisor label was cleared by
// a human back to the matching InputLabel so start() picks them up fresh on
// the next tick. fail() preserves the issue's loop/* label alongside
// SupervisorLabel (see withExtraLabel) so the supervisor sees which step
// broke; removing NeedSupervisor alone therefore leaves the issue in
// InProcessLabel. finish() would then re-process the stale failed run (no
// lock present) and re-escalate within the same tick — which is exactly the
// "restart did not work" symptom from issue #515.
//
// The pass identifies a manual-restart candidate by three conditions:
//   - the issue carries one of this loop's InProcessLabels;
//   - no live per-issue lock is present (otherwise an agent is still running);
//   - the per-issue meta carries manualRestartPendingKey (written by fail()
//     when the previous escalation happened, so we know this is a
//     post-escalation state rather than e.g. a tampered label).
//
// For each candidate it drops the InProcessLabel, restores the matching
// prompt's InputLabel, and consumes the marker. Per-issue budgets and
// session state were already reset by cleanup() inside fail(), so start()
// dispatches a genuinely fresh run.
func (r *Runner) adoptManualRestart(ctx context.Context) error {
	byInProcess := map[string]*config.Prompt{}
	for _, p := range r.Loop.Prompts {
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
	_, pending, err := st.Get(manualRestartPendingKey)
	if err != nil {
		return err
	}
	if !pending {
		return nil
	}
	// Abandon the previous acpx session by bumping the session generation. The
	// escalation that led here happened because resuming the existing session
	// kept failing (e.g. acpx "agent needs reconnect", issue #36); since the
	// session name is otherwise deterministic, a plain re-dispatch would resume
	// that same broken session forever. Bumping the generation makes
	// sessionName resolve to a brand-new session on the next start(), so the
	// manual restart is genuinely fresh. cleanup() does not reset this counter,
	// so the new name sticks for all subsequent runs of the issue.
	gen, err := readCounter(st, sessionGenKey)
	if err != nil {
		return err
	}
	if err := st.Set(sessionGenKey, strconv.Itoa(gen+1)); err != nil {
		return err
	}
	// Restore the matching InputLabel and drop the InProcessLabel: this is
	// the same shape as handleInfraFailure's re-route to InputLabel, so
	// start() picks it up on the next tick (its OpenOnly + concurrency
	// gates still apply). The clone and per-issue budgets were already
	// cleared by cleanup() inside the prior fail(), so start() dispatches a
	// genuinely fresh run.
	if err := r.Tracker.SetLabels(ctx, issue.Number, withLoopLabel(issue, p.InputLabel)); err != nil {
		return err
	}
	if err := st.Delete(manualRestartPendingKey); err != nil {
		return err
	}
	note := fmt.Sprintf(
		"agentloop: `NeedSupervisor` was cleared; restoring `%s` so a fresh agent run is dispatched on the next tick. "+
			"A brand-new acpx session is started (the previous one is abandoned), so a stuck session is not resumed again.",
		p.InputLabel)
	if err := r.Tracker.CreateComment(ctx, issue.Number, note); err != nil {
		return err
	}
	log.Printf("manual-restart: issue %d: restored %s after %s was cleared",
		issue.Number, p.InputLabel, SupervisorLabel)
	r.refreshAndSummarize(ctx, issue.Number)
	return nil
}
