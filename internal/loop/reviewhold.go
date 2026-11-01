package loop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	forges "github.com/git-pkgs/forge"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/lock"
)

// ReviewBlockedLabel marks an issue whose review could not run because the
// reviewing agent cannot start at all. It is a *marker*, not a state: the issue
// keeps sitting at the review prompt's InputLabel and resumes the moment the
// reviewer works again, which is exactly what distinguishes it from
// SupervisorLabel — nobody has to clear it by hand.
//
// Before issue #1411 this condition stamped NeedSupervisor on every issue that
// reached review, so one broken reviewer looked like N independent per-issue
// failures and was indistinguishable from a genuinely bad PR.
const ReviewBlockedLabel = "review-blocked"

// reviewBlockedLabelDesc is the description EnsureLabel gives the marker label,
// so a reader of the forge's label list knows it clears itself.
const reviewBlockedLabelDesc = "agentloop: blocked on a review that could not run — the reviewing agent " +
	"cannot start. The issue waits at the review input label and resumes automatically; " +
	"no human action is needed unless the notification says otherwise."

// reviewerHoldBackstop bounds the park when nobody fixes the reviewer. Like
// authHoldBackstop it is NOT the primary release signal — a successful review run
// clears the hold — it just guarantees a transient fault is eventually retried
// instead of parking the lane forever. Same duration, same reasoning.
const reviewerHoldBackstop = 30 * time.Minute

// cooldownReasonReviewerDown tags the wait-state chip of an issue queued behind a
// parked review lane. It is deliberately NOT a cooldownFile.Reason — nothing
// writes it to cooldown.json, because a cooldown gates ALL dispatch and the park
// must stop only the review lane. It exists so renderCooldownChip can say *why*
// an issue is paused without inventing a second chip plumbing.
const cooldownReasonReviewerDown = "reviewer-down"

// workerPreflightErrorKind is the error.data.errorKind the worker's own
// environment preflight records (run-issue's preflightErrorKind). Spelled out
// here because the worker lives in the root package, which imports this one.
const workerPreflightErrorKind = "worker_preflight_failed"

// reviewerHoldDetailMax caps the cause persisted on the park record, quoted into
// the issue comment and sent to the Notifier. Generous next to authHoldDetailMax
// because issue #1411's whole point is that the reviewer's real error — a gemini
// ACP `data.details` payload, not a bare "Internal error" — must survive to the
// issue; the untruncated output still reaches the run's stderr page.
const reviewerHoldDetailMax = 800

// holdDetail normalizes a failure message for storage on a hold record and for
// quoting into an issue comment: acpx's cosmetic session banner stripped (so it
// never masquerades as the failure), collapsed to a single line, truncated.
// authHoldDetail's shape, with the reviewer's larger cap.
func holdDetail(msg string) string {
	msg = strings.TrimSpace(stripAcpxSessionBanner(msg))
	msg = strings.Join(strings.Fields(msg), " ")
	if r := []rune(msg); len(r) > reviewerHoldDetailMax {
		msg = strings.TrimSpace(string(r[:reviewerHoldDetailMax])) + "…"
	}
	return msg
}

// reviewStartRetriesKey counts the bounded retries a review run gets before the
// lane is parked. A reviewer-start failure cannot use the agent restart budget:
// maybeRestart resumes a *persisted acpx session* and an ensureSession failure
// means no session exists, and its same-signature branch escalates to
// NeedSupervisor itself — the very outcome being removed. So it rides the infra
// budget (p.MaxInfraRetries + infraBackoff), the precedent this repo already set
// for "the worker never reached the agent" in #1366. A genuine flake still gets
// its review; a deterministic fault spends the budget and then arms the hold.
// Cleared by cleanup on terminal transitions, so each episode gets its own ladder.
const reviewStartRetriesKey = "review-start-retries"

// reviewerHoldNotifiedKey is the per-issue meta key recording which reviewer-hold
// episode this issue has already been told about. The episode signature is the
// idempotency key, exactly as authNotifiedCredsKey is for the auth hold: the
// backstop deliberately elapses and re-arms, and #799's lesson is that "the hold
// expired and we failed again" must not earn a second comment.
const reviewerHoldNotifiedKey = "reviewer-hold-notified"

// reviewerHoldFile is the on-disk shape of the review lane's park record. It
// lives beside cooldown.json but is deliberately NOT part of it: the cooldown
// gates ALL dispatch via eligible(), and a broken reviewer must stop only the
// review lane — the fleet has to keep coding.
type reviewerHoldFile struct {
	// Until is the backstop deadline. The lane re-probes once it elapses.
	Until time.Time `json:"until"`

	// Prompt, Tool and Agent name what could not start, so the notification and
	// the log line point at a configuration rather than at "the reviewer".
	Prompt string `json:"prompt,omitempty"`
	Tool   string `json:"tool,omitempty"`
	Agent  string `json:"agent,omitempty"`

	// Detail is the sanitized cause the failing run reported — with issue #1411's
	// ensure-error extraction in place, this is gemini's own message rather than
	// the "Internal error" it used to be flattened to.
	Detail string `json:"detail,omitempty"`

	// Signature is the episode key: reviewerHoldEpisode(Detail). Two failures
	// belong to the same episode exactly when they are failing the same way, so
	// only a genuinely different cause earns a second comment and a second
	// notification.
	Signature string `json:"signature,omitempty"`

	// ArmedAt is when the episode started (preserved across re-arms), so an
	// operator reading the file can tell a five-minute blip from a day-long park.
	ArmedAt time.Time `json:"armedAt,omitempty"`
}

func (r *Runner) reviewerHoldPath() string {
	return filepath.Join(filepath.Dir(r.IssuesDir), "reviewer-hold.json")
}

// readReviewerHold returns the recorded park, or the zero value when none
// exists. A corrupt file is an error rather than a silent "no hold": silently
// un-parking would resume dispatching into a known-broken reviewer.
func (r *Runner) readReviewerHold() (reviewerHoldFile, error) {
	data, err := os.ReadFile(r.reviewerHoldPath())
	if errors.Is(err, os.ErrNotExist) {
		return reviewerHoldFile{}, nil
	}
	if err != nil {
		return reviewerHoldFile{}, err
	}
	var h reviewerHoldFile
	if err := json.Unmarshal(data, &h); err != nil {
		return reviewerHoldFile{}, fmt.Errorf("parse %s: %w", r.reviewerHoldPath(), err)
	}
	return h, nil
}

func (r *Runner) writeReviewerHold(h reviewerHoldFile) error {
	data, err := json.Marshal(h)
	if err != nil {
		return err
	}
	return os.WriteFile(r.reviewerHoldPath(), data, 0o644)
}

func (r *Runner) clearReviewerHold() error {
	err := os.Remove(r.reviewerHoldPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// activeReviewerHold returns the park that is currently in effect, if any. An
// elapsed backstop reads as inactive WITHOUT clearing the file: the signature
// has to survive so the re-probe's failure is recognised as the same episode and
// stays silent (issue #799's lesson, applied to this lane).
func (r *Runner) activeReviewerHold() (reviewerHoldFile, bool, error) {
	h, err := r.readReviewerHold()
	if err != nil {
		return reviewerHoldFile{}, false, err
	}
	if h.Until.IsZero() || !r.now().Before(h.Until) {
		return h, false, nil
	}
	return h, true, nil
}

// reviewerStartFailed reports whether a failed run never produced a verdict
// *because the agent never ran* — the class a per-issue escalation is the wrong
// answer for, because every other issue reaching review will fail the same way.
// It is deliberately narrow: a pre-prompt staging failure, i.e. acpx's session
// setup, the repo's workspace setup script, or acpx's queue-dir preflight.
//
// Explicitly NOT in the class:
//
//   - a run that produced stream output and then died, a timeout, an OOM, an
//     empty final message, or a verdict-less completion. Those are about THIS
//     review, not about the reviewer, so they keep their per-issue handling —
//     sweeping a mid-review crash in here would hide a real defect behind a
//     fleet-level park.
//   - worker_preflight_failed. It reads like a member of this class, but #1366
//     deliberately routes it to the MaxInfraRetries budget because it means the
//     worker Pod's own environment setup failed — which is not reviewer-specific
//     and affects every lane equally. Parking only the review lane would both
//     misname the fault and regress that routing.
func reviewerStartFailed(res agent.Result) bool {
	// Expressed over preAgentFailureReason so the class has one definition and
	// the exclusion documented above holds by construction: a
	// worker_preflight_failed result maps to reasonPreflight, which is absent
	// from the cases below.
	switch preAgentFailureReason(res) {
	case reasonSessionSetup, reasonWorkspaceSetup, reasonQueueDirPreflight:
		return true
	}
	return false
}

// reviewerStartFailure is reviewerStartFailed plus the one case that needs the
// resolved agent to judge: an auth failure on a review run whose agent is NOT
// claude.
//
// That case has to be caught here or not at all. handleAuthHold reasons entirely
// about $HOME/.claude/.credentials.json — its episode key is that file's
// fingerprint and its release condition is that file reporting a valid token —
// so a gemini 401 reaching it parks ALL dispatch on a credential that is
// perfectly fine, and the park never auto-releases because nothing about the
// claude credential ever changes. Parking just the review lane names the right
// fault and releases on the right signal.
func (r *Runner) reviewerStartFailure(ctx context.Context, p *config.Prompt, issue forges.Issue, res agent.Result, runDir string) bool {
	if reviewerStartFailed(res) {
		return true
	}
	if _, ok := authFailure(res, runDir); !ok {
		return false
	}
	agentName := r.reviewAgentOf(ctx, p, issue)
	return agentName != "" && agentName != "claude"
}

// reviewerRecovered reports whether a finished review run proves the reviewing
// agent can start again — the signal that releases the park.
//
// It demands positive evidence: the run must have got past the staging failures
// the park is about AND produced something (a terminal result, or any stream
// output at all). A run that produced nothing is no evidence either way —
// resIsEmpty is the "worker died before reaching the agent" signature — so it
// leaves the park in place rather than un-parking on a coincidence and letting
// every queued issue pile into a reviewer that is still broken.
func (r *Runner) reviewerRecovered(ctx context.Context, p *config.Prompt, issue forges.Issue, res agent.Result, runDir string) bool {
	if r.reviewerStartFailure(ctx, p, issue, res, runDir) {
		return false
	}
	// Any other pre-agent failure (the worker preflight, a capability probe)
	// never reached the reviewer either, so it proves nothing about it.
	if preAgentFailureReason(res) != "" {
		return false
	}
	return res.Success || !resIsEmpty(res)
}

// reviewToolResolvable reports whether p's configured tool: still resolves, so
// a review prompt can refuse to run rather than fall back to the base agent.
// Config-load validation rejects an unknown tool, so a failure here means the
// acpx-config changed underneath a running loop. nil for a prompt with no tool:
// — the same-agent-review question is a doctor finding, not a runtime fault.
func (r *Runner) reviewToolResolvable(p *config.Prompt) error {
	if p.Tool == "" || r.Acpx == nil {
		return nil
	}
	if _, err := r.Acpx.ResolveTool(p.Tool); err != nil {
		return fmt.Errorf("the %s prompt's tool %q does not resolve in this repo's acpx-config, so there is no "+
			"reviewing agent to run: %w", p.Name, p.Tool, err)
	}
	return nil
}

// runsOnClaude reports whether a run of p on this issue resolves to the claude
// agent, so the caller can tell a fleet Claude outage from one agent's own auth
// problem. An unresolvable config reads as claude: that is the historical
// behaviour, and the fleet auth hold self-releases, so erring that way cannot
// strand anything.
//
// handleAuthHold is gated on this because it reasons exclusively about
// $HOME/.claude/.credentials.json — a codex or gemini 401 reaching it parks all
// dispatch on a credential that is fine, and never releases, because nothing
// about the claude credential will change (issue #1411).
func (r *Runner) runsOnClaude(ctx context.Context, p *config.Prompt, issue forges.Issue) bool {
	name := r.reviewAgentOf(ctx, p, issue)
	return name == "" || name == "claude"
}

// reviewAgentOf names the agent a run of p would use, or "" when it cannot be
// determined. Used to decide whether an auth failure belongs to the reviewer or
// to the fleet's Claude credential, and to label the park.
func (r *Runner) reviewAgentOf(ctx context.Context, p *config.Prompt, issue forges.Issue) string {
	cfg := r.acpxFor(ctx, p, issue)
	if cfg == nil {
		return ""
	}
	return cfg.Agent
}

// retryReviewerStart gives a reviewer that could not start a bounded second
// chance before the lane is parked, on the infra budget and the infra backoff
// (see reviewStartRetriesKey). It reports whether a retry was scheduled; false
// means the budget is spent and the caller must arm the hold.
func (r *Runner) retryReviewerStart(ctx context.Context, p *config.Prompt, issue forges.Issue, cause string) (bool, error) {
	n := issue.Number
	st := r.store(n)
	count, err := readCounter(st, reviewStartRetriesKey)
	if err != nil {
		return false, err
	}
	if p.MaxInfraRetries <= 0 || count >= p.MaxInfraRetries {
		return false, nil
	}
	next := count + 1
	delay := infraBackoff(next)
	if err := st.Set(reviewStartRetriesKey, strconv.Itoa(next)); err != nil {
		return false, err
	}
	// eligible() already honours this gate, so the re-dispatch waits out the
	// backoff instead of firing again on the next tick.
	if err := st.Set(infraNextAttemptKey, r.now().Add(delay).UTC().Format(time.RFC3339)); err != nil {
		return false, err
	}
	// The agent never ran, so this attempt's session/prompt bookkeeping is stale.
	_ = st.Delete(promptKey)
	_ = st.Delete(sessionKey)
	_ = lock.Release(r.lockPath(n))
	if err := r.moveLoopLabel(ctx, p, issue, p.InputLabel); err != nil {
		return false, err
	}
	slog.WarnContext(ctx, "reviewing agent failed to start; retrying before parking the review lane",
		"component", "review", "loop", r.Repo.Name, "issue", n, "prompt", p.Name,
		"attempt", next, "budget", p.MaxInfraRetries, "delay", delay, "cause", cause)
	r.refreshAndSummarize(ctx, n)
	return true, nil
}

// armReviewerHold parks the review lane after a reviewer-start failure has spent
// its retry budget, and raises exactly ONE escalation per episode naming the
// cause — instead of stamping NeedSupervisor on every issue that reaches review
// (issue #1411).
//
// The issue that armed the hold goes back to the review prompt's InputLabel with
// ReviewBlockedLabel on it: unreviewed, un-advanced, and resumable without a
// human touching a label. Nothing routes, nothing escalates, and the review's
// cycle bookkeeping is left intact — the review never happened, so it must not
// cost a cycle.
//
// Shaped on handleAuthHold, which is the same problem one lane over: park, one
// loud fleet line, one notification per episode rather than per issue, auto-
// release on recovery, timed backstop so a transient fault is eventually retried.
// Like every hold in this codebase it is per-Runner, so a two-repo fleet hitting
// the same broken reviewer arms two holds — the existing granularity, and still a
// collapse of "one escalation per issue" to "one per loop".
func (r *Runner) armReviewerHold(ctx context.Context, p *config.Prompt, issue forges.Issue, cause string) error {
	detail, episode, err := r.parkReviewLane(ctx, p, r.reviewAgentOf(ctx, p, issue), cause)
	if err != nil {
		return err
	}
	// Counted here rather than in parkReviewLane: this is the one caller that
	// corresponds to a run that actually failed. parkReviewLane's other caller
	// (a review prompt whose tool: stopped resolving) runs per tick, and counting
	// that would turn a run counter into a tick counter — reviewerHeldSkipped is
	// what carries the steady state of a park.
	r.stats.reviewerHeld++
	_ = lock.Release(r.lockPath(issue.Number))
	if err := r.Tracker.EnsureLabel(ctx, ReviewBlockedLabel, reviewBlockedLabelDesc); err != nil {
		return err
	}
	fresh, err := r.freshIssue(ctx, issue)
	if err != nil {
		return err
	}
	// ReviewBlockedLabel rides along as a non-loop label, so the move keeps it
	// and still parks or names any loop/* label added while the review ran.
	if !hasLabel(fresh, ReviewBlockedLabel) {
		fresh.Labels = append(fresh.Labels, forges.Label{Name: ReviewBlockedLabel})
	}
	if err := r.writeLoopLabel(ctx, p, fresh, p.InputLabel, queueClobbered); err != nil {
		return err
	}
	// cleanup drops the per-attempt bookkeeping (including reviewStartRetriesKey,
	// so the post-backstop probe gets a fresh ladder) but leaves the review cycle
	// state alone: no review happened, so no cycle was spent. The review lane
	// runs again later, so a parked handoff stays for that run's finish.
	r.cleanupKeepingQueue(issue.Number)
	// One park comment per issue per episode, idempotency key = the episode
	// signature. The backstop deliberately elapses and re-arms, so "the hold
	// expired and we failed again" must not earn a second comment (#799).
	st := r.store(issue.Number)
	have, _, err := st.Get(reviewerHoldNotifiedKey)
	if err != nil {
		return err
	}
	if strings.TrimSpace(have) != episode {
		note := fmt.Sprintf(
			"agentloop: the `%s` prompt's reviewing agent cannot start, so this pull request has **not** been "+
				"reviewed and nothing has been escalated. The review lane is parked until the reviewer works again; "+
				"this issue waits at `%s` and resumes on its own — there is no label to clear.\n\n"+
				"Reported cause: %s\n\nSee [AgentLoop UI](%s) for the failing run's output.",
			p.Name, p.InputLabel, detail,
			fmt.Sprintf("%s/issues/%s/%d", uiLinkBaseURL, r.Repo.Name, issue.Number))
		if err := r.Tracker.CreateComment(ctx, issue.Number, note); err != nil {
			return err
		}
		if err := st.Set(reviewerHoldNotifiedKey, episode); err != nil {
			return err
		}
	}
	r.refreshAndSummarize(ctx, issue.Number)
	return nil
}

// parkReviewLane writes (or refreshes) the park record and raises the
// per-episode fleet signals — one log line, one notification. It is the half of
// armReviewerHold that is not about a particular issue, so a fault with no issue
// to attribute it to (a review prompt whose tool: no longer resolves, found
// before any run is dispatched) can park the lane too.
//
// Returns the normalized detail and the episode signature so the caller can key
// its per-issue comment on the same episode.
func (r *Runner) parkReviewLane(ctx context.Context, p *config.Prompt, agentName, cause string) (detail, episode string, err error) {
	detail = holdDetail(cause)
	episode = reviewerHoldEpisode(detail)
	prev, err := r.readReviewerHold()
	if err != nil {
		return "", "", err
	}
	// Only a genuinely different cause starts a new episode. An elapsed backstop
	// that re-armed the SAME failure is the same event, so it stays silent —
	// otherwise the park would comment and notify every 30 minutes forever (#799).
	newEpisode := prev.Signature == "" || prev.Signature != episode
	armedAt := prev.ArmedAt
	if newEpisode || armedAt.IsZero() {
		armedAt = r.now()
	}
	if err := r.writeReviewerHold(reviewerHoldFile{
		Until:     r.now().Add(reviewerHoldBackstop),
		Prompt:    p.Name,
		Tool:      p.Tool,
		Agent:     agentName,
		Detail:    detail,
		Signature: episode,
		ArmedAt:   armedAt,
	}); err != nil {
		return "", "", err
	}
	if !newEpisode {
		return detail, episode, nil
	}
	// One loud, fleet-level line the moment the lane parks — the single signal an
	// operator tailing logs needs, independent of the Notifier below so it fires
	// even when none is wired.
	slog.ErrorContext(ctx, "REVIEW LANE PARKED — the reviewing agent cannot start",
		"component", "review", "loop", r.Repo.Name, "prompt", p.Name,
		"tool", p.Tool, "agent", agentName, "cause", detail,
		"remediation", "fix the reviewing agent (its credentials, its model id, or the prompt's tool:); "+
			"issues wait at the review input label and resume on their own once a review run succeeds")
	if r.Notifier == nil {
		return detail, episode, nil
	}
	title := fmt.Sprintf("[%s] review agent cannot start", r.Repo.Name)
	body := fmt.Sprintf(
		"The %q prompt (tool %q, agent %q) on repo %s cannot start its agent, so no pull request is being "+
			"reviewed. The review lane is parked; coding continues. Nothing has been escalated to "+
			"NeedSupervisor — issues wait at %s and resume automatically once a review run succeeds.\n\n"+
			"Reported cause: %s",
		p.Name, p.Tool, agentName, r.Repo.Name, p.InputLabel, detail)
	if nErr := r.Notifier.Notify(ctx, title, body); nErr != nil {
		slog.ErrorContext(ctx, "reviewer-hold notify failed", "component", "review", "err", nErr)
	}
	return detail, episode, nil
}

// reviewerHoldVolatileRE matches the per-issue and per-run tokens a reviewer
// failure message carries: the acpx session name (which embeds the issue
// number), bare uuids, and any remaining `issue-<N>`.
var reviewerHoldVolatileRE = regexp.MustCompile(
	`agentloop-[A-Za-z0-9._-]+|[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}|issue-\d+`)

// reviewerHoldEpisode hashes a cause into the park's episode key, after removing
// the tokens that differ between two issues failing the exact same way.
//
// This matters because the cause starts with acpx's own wording — `acpx sessions
// ensure "agentloop-<repo>-issue-<N>-review": …` — so hashing it verbatim would
// give every issue its own episode. The park is per-loop, and after the backstop
// elapses it is usually a *different* issue that probes and re-arms; without the
// normalization that re-arm would read as a new event and earn a second
// notification every 30 minutes, which is the #799 failure mode this is
// explicitly built to avoid.
func reviewerHoldEpisode(detail string) string {
	return crashSignature(reviewerHoldVolatileRE.ReplaceAllString(detail, "·"))
}

// reviewLaneParked short-circuits start() for a ReviewsPR prompt whose lane is
// held: it stamps the marker on every queued input issue (idempotent, no comment,
// no notification) and reports true so no run is dispatched. That is what turns
// "N issues each burn a retry ladder and an escalation" into "N issues visibly
// queued behind one named fault".
//
// Scoped to the review prompt on purpose: the cooldown file would have stopped
// the whole fleet, and a broken reviewer is no reason to stop coding.
func (r *Runner) reviewLaneParked(ctx context.Context, p *config.Prompt) (bool, error) {
	if !p.ReviewsPR {
		return false, nil
	}
	// A review prompt whose tool: does not resolve is a fleet-wide config fault,
	// and the run acpxFor would otherwise fall back to is a review on the agent
	// that wrote the code — theatre docs/features.md forbids outright. Park the
	// lane instead: not reviewing is strictly better than pretending to.
	if err := r.reviewToolResolvable(p); err != nil {
		if _, _, pErr := r.parkReviewLane(ctx, p, "", err.Error()); pErr != nil {
			return true, pErr
		}
	}
	h, active, err := r.activeReviewerHold()
	if err != nil {
		return false, err
	}
	if !active {
		return false, nil
	}
	slog.WarnContext(ctx, "review lane parked; leaving issues queued at the review input label",
		"component", "review", "loop", r.Repo.Name, "prompt", p.Name,
		"agent", h.Agent, "cause", h.Detail, "backstop", h.Until.UTC().Format(time.RFC3339))
	inputs, err := r.Tracker.ListIssuesByLabel(ctx, p.InputLabel, p.OpenOnly)
	if err != nil {
		return true, err
	}
	var ensured bool
	for _, issue := range inputs {
		r.stats.reviewerHeldSkipped++
		if hasLabel(issue, ReviewBlockedLabel) {
			continue
		}
		if !ensured {
			if err := r.Tracker.EnsureLabel(ctx, ReviewBlockedLabel, reviewBlockedLabelDesc); err != nil {
				return true, err
			}
			ensured = true
		}
		if err := r.Tracker.SetLabels(ctx, issue.Number, appendLabel(labelNames(issue), ReviewBlockedLabel)); err != nil {
			return true, err
		}
	}
	return true, nil
}

// releaseReviewerHold un-parks the review lane after a review run started
// successfully: the fault is gone, so the marker comes off every issue carrying
// it and the per-issue episode keys are dropped so a future park comments again.
// A no-op (and forge-call-free) when no hold is recorded, which is the normal case.
func (r *Runner) releaseReviewerHold(ctx context.Context) error {
	h, err := r.readReviewerHold()
	if err != nil {
		return err
	}
	if h.Signature == "" && h.Until.IsZero() {
		return nil
	}
	if err := r.clearReviewerHold(); err != nil {
		return err
	}
	slog.InfoContext(ctx, "review lane released — the reviewing agent started again",
		"component", "review", "loop", r.Repo.Name, "prompt", h.Prompt, "agent", h.Agent,
		"parkedFor", r.now().Sub(h.ArmedAt).Round(time.Second).String())
	blocked, err := r.Tracker.ListIssuesByLabel(ctx, ReviewBlockedLabel, false)
	if err != nil {
		return err
	}
	for _, issue := range blocked {
		_ = r.store(issue.Number).Delete(reviewerHoldNotifiedKey)
		if err := r.Tracker.SetLabels(ctx, issue.Number, withoutLabel(labelNames(issue), ReviewBlockedLabel)); err != nil {
			return err
		}
	}
	return nil
}

// withoutLabel returns labels with name removed. The mirror of appendLabel.
func withoutLabel(labels []string, name string) []string {
	out := make([]string, 0, len(labels))
	for _, l := range labels {
		if l == name {
			continue
		}
		out = append(out, l)
	}
	return out
}

// effectiveReviewerHold returns the active park as a wait-state chip snapshot, or
// the zero value when the lane is running. Mirrors effectiveCooldown: a read
// error is logged and collapses to "no hold" so a corrupt file cannot blank the
// wait-state block on every open issue.
func (r *Runner) effectiveReviewerHold(ctx context.Context) waitStateCooldown {
	h, active, err := r.activeReviewerHold()
	if err != nil {
		slog.WarnContext(ctx, "read reviewer hold for wait-state chip", "component", "review", "loop", r.Repo.Name, "err", err)
		return waitStateCooldown{}
	}
	if !active {
		return waitStateCooldown{}
	}
	return waitStateCooldown{Until: h.Until, Reason: cooldownReasonReviewerDown}
}
