package loop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	forges "github.com/git-pkgs/forge"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/lock"
)

// capabilityProbeErrorKind is the error.data.errorKind the worker stages when one
// of the repo's own capability probes (Config.PreflightCommands) failed
// (run-issue's capabilityProbeErrorKind). Spelled out here because the worker
// lives in the root package, which imports this one.
const capabilityProbeErrorKind = "capability_probe_preflight_failed"

// cooldownReasonProbeDown tags the synthetic cooldown getCooldownFile returns
// while the probe hold is active. Like cooldownReasonReviewerDown it is never
// written to cooldown.json: the hold has its own file, so it cannot clobber (or
// be clobbered by) a quota or auth cooldown.
const cooldownReasonProbeDown = "probe-down"

// probeHoldThreshold is how many consecutive capability-probe failures, across
// the loop's issues, arm the hold. The probes are the same commands for every
// issue of the loop, so a second failure in a row is a fault of the loop's
// environment, not of the issue that happened to hit it. One failure alone still
// takes the ordinary per-issue infra retry, so a single flake parks nothing.
const probeHoldThreshold = 2

// probeHoldBackstop bounds the park when nobody fixes the environment. The
// release signal is a run that gets past the probes; the backstop only
// guarantees one re-probe every so often. Same duration and reasoning as
// reviewerHoldBackstop and authHoldBackstop.
const probeHoldBackstop = 30 * time.Minute

// probeHoldStaleAfter ends an unarmed streak nobody refreshed: one failure long
// ago and one now are not "two in a row", so the fresh one starts over at one.
const probeHoldStaleAfter = 2 * probeHoldBackstop

// probeHoldNotifiedKey is the per-issue meta key recording which probe-hold
// episode this issue has already been told about — reviewerHoldNotifiedKey's
// idempotency rule (#799), applied to this hold. The value is probeHoldEpisodeKey,
// so a backstop re-arm stays silent while a park after a release comments again.
const probeHoldNotifiedKey = "probe-hold-notified"

// probeHoldFile is the on-disk record of the loop's capability-probe failures.
// It exists from the first failure on (Until zero: a streak, not yet a park) so
// the second failure — usually on a different issue — can see the first.
type probeHoldFile struct {
	// Failures is the number of consecutive probe failures. Any run that gets
	// past the probes removes the file, which resets it.
	Failures int `json:"failures"`

	// Until is the backstop deadline of an armed hold; zero while the streak is
	// below probeHoldThreshold.
	Until time.Time `json:"until,omitzero"`

	// Detail is the sanitized failure message of the latest failure: the probe
	// command and the tail of its output.
	Detail string `json:"detail,omitempty"`

	// Signature is the episode key (reviewerHoldEpisode(Detail)); only a
	// different cause earns a second notification.
	Signature string `json:"signature,omitempty"`

	// ArmedAt is when the current episode was armed, preserved across re-arms;
	// zero until the hold arms for the first time.
	ArmedAt time.Time `json:"armedAt,omitzero"`

	// LastFailureAt is when the latest probe failure was recorded. Only a run
	// dispatched after it can release the hold: a run that started before the
	// environment broke passed its probes back then, which says nothing now.
	LastFailureAt time.Time `json:"lastFailureAt,omitzero"`
}

func (r *Runner) probeHoldPath() string {
	return filepath.Join(filepath.Dir(r.IssuesDir), "probe-hold.json")
}

// readProbeHold returns the recorded streak/park, or the zero value when none
// exists. A corrupt file is an error rather than a silent "no hold": silently
// un-parking would dispatch every queued issue into a known-broken environment.
func (r *Runner) readProbeHold() (probeHoldFile, error) {
	data, err := os.ReadFile(r.probeHoldPath())
	if errors.Is(err, os.ErrNotExist) {
		return probeHoldFile{}, nil
	}
	if err != nil {
		return probeHoldFile{}, err
	}
	var h probeHoldFile
	if err := json.Unmarshal(data, &h); err != nil {
		return probeHoldFile{}, fmt.Errorf("parse %s: %w", r.probeHoldPath(), err)
	}
	return h, nil
}

func (r *Runner) writeProbeHold(h probeHoldFile) error {
	data, err := json.Marshal(h)
	if err != nil {
		return err
	}
	return os.WriteFile(r.probeHoldPath(), data, 0o644)
}

// activeProbeHold returns the hold when it is armed. An armed hold stays in
// effect after its backstop elapses — that only makes one re-probe due (see
// probeGate) — until a run passes the probes and releases it.
func (r *Runner) activeProbeHold() (probeHoldFile, bool, error) {
	h, err := r.readProbeHold()
	if err != nil {
		return probeHoldFile{}, false, err
	}
	return h, !h.ArmedAt.IsZero(), nil
}

// probeHoldCooldown is the hold, while its backstop runs, as the synthetic
// cooldown getCooldownFile merges in; the zero value otherwise. Expressing the
// park as a cooldown makes every path that already waits out a cooldown —
// start's eligibility (with a loop-level skip reason), the CI-fix and
// conflict-fix relaunches, the restart retry — wait it out too. Once the
// backstop elapses the cooldown lifts and probeGate takes over, so a quota or
// auth cooldown is judged on its own again.
func (r *Runner) probeHoldCooldown() (cooldownFile, error) {
	h, armed, err := r.activeProbeHold()
	if err != nil || !armed || !r.now().Before(h.Until) {
		return cooldownFile{}, err
	}
	return cooldownFile{Until: h.Until, Reason: cooldownReasonProbeDown, Detail: h.Detail}, nil
}

// probeBackstopRunning reports whether an armed hold's backstop still runs, for
// a lane that wants to skip expensive preparation early without claiming the
// re-probe (it calls probeGate right before it dispatches).
func (r *Runner) probeBackstopRunning() (bool, error) {
	h, armed, err := r.activeProbeHold()
	return armed && r.now().Before(h.Until), err
}

// probeGate is called by every lane immediately before it dispatches a worker
// (after its own budget, rate-limit and dependency checks), and reports whether
// the dispatch must wait. Every lane would run the same failing probes:
//
//   - no armed hold: dispatch;
//   - armed, backstop running: wait — the lane's work is still there next tick;
//   - armed, backstop elapsed: this dispatch is the one re-probe. It claims the
//     slot by moving the backstop forward, so every other lane waits again.
//
// Claiming here rather than in eligible() means any lane can carry the
// re-probe — a loop with only CI-fix or PR-feedback work still recovers — and
// a candidate that is skipped later (unmet dependencies, a full lane) cannot
// burn the slot. A re-probe that fails re-arms the hold; one that passes the
// probes releases it when the run finishes.
func (r *Runner) probeGate() (bool, error) {
	h, armed, err := r.activeProbeHold()
	if err != nil || !armed {
		return false, err
	}
	if r.now().Before(h.Until) {
		return true, nil
	}
	h.Until = r.now().Add(probeHoldBackstop)
	if err := r.writeProbeHold(h); err != nil {
		return true, err
	}
	slog.InfoContext(context.Background(), "loop parked on a failing capability probe; dispatching one re-probe",
		"component", "loop", "loop", r.Repo.Name, "cause", h.Detail)
	return false, nil
}

// handleProbeFailure routes a run whose worker failed one of the repo's
// capability probes. It reports whether it handled the run; false means the
// streak is still below probeHoldThreshold and the caller must take the ordinary
// per-issue infra retry.
//
// Once armed, the hold parks the whole loop and escalates nothing: the issue goes
// back to its InputLabel without spending its infra budget, and the fault is
// raised once per episode — one ERROR line, one notification — instead of as one
// NeedSupervisor escalation per issue after each burned its own budget (issue
// #1481). It releases on its own when a run gets past the probes again.
func (r *Runner) handleProbeFailure(ctx context.Context, p *config.Prompt, issue forges.Issue, res agent.Result, runDir string) (bool, error) {
	prev, err := r.readProbeHold()
	if err != nil {
		return false, err
	}
	// Only an unarmed streak goes stale. An armed hold ends only when a run
	// passes the probes; resetting it on a failure would open the gate.
	if prev.ArmedAt.IsZero() && !prev.LastFailureAt.IsZero() && r.now().Sub(prev.LastFailureAt) > probeHoldStaleAfter {
		prev = probeHoldFile{}
	}
	detail := holdDetail(res.ErrorMessage)
	episode := reviewerHoldEpisode(detail)
	h := probeHoldFile{
		Failures:      prev.Failures + 1,
		Detail:        detail,
		Signature:     episode,
		ArmedAt:       prev.ArmedAt,
		LastFailureAt: r.now(),
	}
	if h.Failures < probeHoldThreshold {
		return false, r.writeProbeHold(h)
	}
	// Only a genuinely different cause starts a new episode: a backstop re-probe
	// that fails the same way is the same event and stays silent (#799).
	newEpisode := prev.ArmedAt.IsZero() || prev.Signature != episode
	if newEpisode {
		h.ArmedAt = r.now()
	}
	h.Until = r.now().Add(probeHoldBackstop)
	if err := r.writeProbeHold(h); err != nil {
		return true, err
	}
	r.stats.probeHeld++
	// run-stats.json is already written by the caller (finishOne's failure
	// branch); start-failure.json names the probe for the run's page.
	writeStartFailure(runDir, agent.StartFailure{Reason: reasonCapabilityProbe, Message: detail}, "infra", r.now())
	if newEpisode {
		r.announceProbeHold(ctx, h)
	}
	n := issue.Number
	st := r.store(n)
	// The agent never ran: drop this attempt's session/prompt bookkeeping, as
	// handleInfraFailure does, so the post-release dispatch starts fresh.
	_ = st.Delete(promptKey)
	_ = st.Delete(sessionKey)
	_ = lock.Release(r.lockPath(n))
	if err := r.moveLoopLabel(ctx, p, issue, p.InputLabel); err != nil {
		return true, err
	}
	have, _, err := st.Get(probeHoldNotifiedKey)
	if err != nil {
		return true, err
	}
	if key := probeHoldEpisodeKey(h); strings.TrimSpace(have) != key {
		note := fmt.Sprintf(
			"agentloop: this repo's capability probe failed on %d runs in a row, so the loop is paused and "+
				"nothing has been escalated. This issue waits at `%s` and resumes on its own once a run gets "+
				"past the probes again — there is no label to clear.\n\nReported cause: %s",
			h.Failures, p.InputLabel, detail)
		note = r.appendRunLinks(note, "", filepath.Base(runDir), n)
		if err := r.Tracker.CreateComment(ctx, n, note); err != nil {
			return true, err
		}
		if err := st.Set(probeHoldNotifiedKey, key); err != nil {
			return true, err
		}
	}
	r.refreshAndSummarize(ctx, n)
	return true, nil
}

// probeHoldEpisodeKey identifies one park: its cause and when it was armed.
func probeHoldEpisodeKey(h probeHoldFile) string {
	return h.Signature + "@" + h.ArmedAt.UTC().Format(time.RFC3339)
}

// announceProbeHold raises the per-episode fleet signals: one loud log line,
// independent of the Notifier so it fires even when none is wired, and one
// notification.
func (r *Runner) announceProbeHold(ctx context.Context, h probeHoldFile) {
	slog.ErrorContext(ctx, "LOOP PARKED — the repo's capability probe keeps failing",
		"component", "loop", "loop", r.Repo.Name, "failures", h.Failures, "cause", h.Detail,
		"backstop", h.Until.UTC().Format(time.RFC3339),
		"remediation", "fix the environment the probe checks (or the probe itself, in the repo's preflightCommands); "+
			"issues wait at their input labels and resume on their own once a run passes the probes")
	if r.Notifier == nil {
		return
	}
	title := fmt.Sprintf("[%s] capability probe failing — loop paused", r.Repo.Name)
	body := fmt.Sprintf(
		"The capability probe of repo %s failed on %d runs in a row, so the loop is paused. Nothing has been "+
			"escalated to NeedSupervisor — issues wait at their input labels and resume automatically once a run "+
			"passes the probes (re-probed every %s).\n\nReported cause: %s",
		r.Repo.Name, h.Failures, probeHoldBackstop, h.Detail)
	if err := r.Notifier.Notify(ctx, title, body); err != nil {
		slog.ErrorContext(ctx, "probe-hold notify failed", "component", "loop", "err", err)
	}
}

// probesPassed reports whether a finished run proves the repo's capability
// probes pass. The probes run last in workerPreflight, so any run that failed
// in the agent's own work — or succeeded — passed them. A run that produced
// nothing is no evidence either way, and neither is worker_preflight_failed: the
// worker stages that kind both for checks before the probes and for steps after
// them (restoring the credential, the run inputs, the env), so it cannot say
// whether the probes ran.
func probesPassed(res agent.Result) bool {
	switch res.ErrorKind {
	case capabilityProbeErrorKind, workerPreflightErrorKind:
		return false
	}
	return res.Success || !resIsEmpty(res)
}

// releaseProbeHold removes the streak/park after issue n's run passed the
// probes — provided that run was dispatched after the latest recorded failure.
// The per-issue episode keys can stay: a later park has a new ArmedAt and so a
// new probeHoldEpisodeKey. A no-op when no record exists, the normal case.
func (r *Runner) releaseProbeHold(ctx context.Context, n int) error {
	h, err := r.readProbeHold()
	if err != nil {
		return err
	}
	if h.Failures == 0 {
		return nil
	}
	started, ok, err := r.store(n).LatestRunStart()
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("issue %d finished a run but has no run directory to date it", n)
	}
	if started.Before(h.LastFailureAt) {
		slog.InfoContext(ctx, "run passed the capability probe before the latest probe failure; not releasing",
			"component", "loop", "loop", r.Repo.Name, "issue", n,
			"runStart", started.UTC().Format(time.RFC3339), "lastFailure", h.LastFailureAt.UTC().Format(time.RFC3339))
		return nil
	}
	if err := os.Remove(r.probeHoldPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if !h.ArmedAt.IsZero() {
		slog.InfoContext(ctx, "loop released — a run passed the capability probe again",
			"component", "loop", "loop", r.Repo.Name,
			"parkedFor", r.now().Sub(h.ArmedAt).Round(time.Second).String())
	}
	return nil
}
