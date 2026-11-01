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

// activeProbeHold returns the hold when it is armed and its backstop has not
// elapsed. An elapsed hold reads as inactive WITHOUT clearing the file, so the
// re-probe's failure is recognised as the same episode and stays silent.
func (r *Runner) activeProbeHold() (probeHoldFile, bool, error) {
	h, err := r.readProbeHold()
	if err != nil {
		return probeHoldFile{}, false, err
	}
	if h.Until.IsZero() || !r.now().Before(h.Until) {
		return h, false, nil
	}
	return h, true, nil
}

// probeHoldCooldown is the active hold as the synthetic cooldown getCooldownFile
// merges in, or the zero value. Expressing the park as a cooldown makes every
// path that already waits out a cooldown before dispatching a worker — start's
// eligibility, the CI-fix and conflict-fix relaunches, the restart retry — wait
// it out too, without a second gate at each of them. Every one of those runs
// would execute the same probes and fail the same way.
func (r *Runner) probeHoldCooldown() (cooldownFile, error) {
	h, active, err := r.activeProbeHold()
	if err != nil || !active {
		return cooldownFile{}, err
	}
	return cooldownFile{Until: h.Until, Reason: cooldownReasonProbeDown, Detail: h.Detail}, nil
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
	detail := holdDetail(res.ErrorMessage)
	episode := reviewerHoldEpisode(detail)
	h := probeHoldFile{
		Failures:  prev.Failures + 1,
		Detail:    detail,
		Signature: episode,
		ArmedAt:   prev.ArmedAt,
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
// probes pass. The probes run last in the worker preflight, so any run that
// failed past the preflight — or succeeded — passed them. A run that produced
// nothing, or failed the worker's own generic checks before the probes ran, is
// no evidence either way.
func probesPassed(res agent.Result) bool {
	switch res.ErrorKind {
	case capabilityProbeErrorKind, workerPreflightErrorKind:
		return false
	}
	return res.Success || !resIsEmpty(res)
}

// releaseProbeHold removes the streak/park after a run passed the probes. The
// per-issue episode keys can stay: a later park has a new ArmedAt and so a new
// probeHoldEpisodeKey. A no-op when no record exists, which is the normal case.
func (r *Runner) releaseProbeHold(ctx context.Context) error {
	h, err := r.readProbeHold()
	if err != nil {
		return err
	}
	if h.Failures == 0 && h.Until.IsZero() {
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
