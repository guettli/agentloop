package loop

import (
	"errors"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/guettli/agentloop/internal/lock"
)

// promptKey is the per-issue meta key recording which prompt owns the live
// agent lock. It lets reconcile resolve a lock back to its prompt without a
// tracker query (see reconcile).
const promptKey = "prompt"

// sessionKey is the per-issue meta key recording the acpx session name used
// by this issue's runs. A lock written before this key existed (pre-upgrade)
// has no session entry; finishOne treats those as legacy and does not attempt
// a restart, since there is no session to resume.
const sessionKey = "session"

// sessionGenKey is the per-issue meta key holding a monotonic "session
// generation" counter that is appended to the acpx session name (see
// sessionName). Bumping it abandons the issue's previous, possibly
// unrecoverable, acpx session and forces the next start()/resume to create a
// brand-new one instead of resuming the old record.
//
// fail() bumps it at escalation time (issue #662): the run escalated precisely
// because resuming the existing session kept failing, and because the session
// name is otherwise deterministic, a plain re-dispatch after NeedSupervisor is
// cleared would resume the same broken session forever. The generation bump at
// escalation is what makes the eventual "fresh run" actually fresh.
//
// This used to cite acpx's "agent needs reconnect" as the classic example of
// such a broken session (issue #36). It is not one, and it never was (issue
// #801): that line is acpx's session banner, printed before every prompt, and
// it means only that no queue-owner process is running for the session yet —
// acpx starts one on demand and the run proceeds. It appears on successful runs
// too. The generation bump is still right for genuinely unresumable sessions;
// the example was simply wrong. See agent.authErrorRE.
//
// adoptManualRestart bumps it too, for issues that were escalated before the
// #662 rollout (marker present, no session-gen bump was recorded).
//
// Generation 0 (the default for a missing key) maps to the historical
// un-suffixed name, so existing sessions keep resuming unchanged. Intentionally
// NOT reset by cleanup: the bumped name must survive the cleanup() that fail()
// performs and stick for all subsequent runs of the issue.
const sessionGenKey = "session-generation"

// restartsKey is the per-issue meta key counting how many times the crashed
// acpx process has been relaunched against the same session. Reset by
// cleanup on terminal transitions.
const restartsKey = "restarts"

// costSpentKey is the per-issue meta key accumulating the estimated dollar
// spend of every finished agent run on the issue (see recordRunCost). It backs
// the per-issue cost cap (config.MaxIssueCostUSD, issue #976): the cap compares
// this running total against the limit and escalates to NeedSupervisor once it
// is reached. Intentionally NOT reset by cleanup so the total spans the whole
// issue lifetime (plan + code, every retry and resume) rather than a single
// run; it is instead reset by failWithLabels at escalation time so clearing
// NeedSupervisor re-authorises a fresh budget.
const costSpentKey = "cost-spent-usd"

// infraRetriesKey is the per-issue meta key counting how many times the loop
// runner has re-dispatched the worker after an infrastructure-side failure
// (the Pod never reached the agent — ImagePullBackOff, FailedMount, Job
// DeadlineExceeded before the container started, Evicted, Unschedulable).
// Separate from restartsKey so a flapping cluster does not consume the
// agent-retry budget (issue #216). Reset by cleanup on terminal transitions.
const infraRetriesKey = "infra-retries"

// infraNextAttemptKey is the per-issue meta key storing the RFC3339 timestamp
// of the earliest time the next infra retry may be dispatched (exponential
// backoff). start() skips InputLabel issues whose timestamp is in the future.
// Reset by cleanup on terminal transitions.
const infraNextAttemptKey = "infra-next-attempt"

// capacityWaitNotedKey is the per-issue meta key recording that the issue has
// already been told (once) that it is queued for cluster capacity. Waiting for
// a free Pod slot can span many ticks, and one comment per requeue would bury
// the issue in identical notes — so the note is posted on the first wait and
// suppressed until cleanup clears the key on the next terminal transition
// (issue #1086).
const capacityWaitNotedKey = "capacity-wait-noted"

// timeoutsKey is the per-issue meta key counting how many times the acpx
// session has been resumed after a mid-flight Job timeout (the worker
// container ran but was killed by activeDeadlineSeconds). Separate from
// restartsKey (process crashes) and infraRetriesKey (worker never started)
// so the three failure-mode budgets do not interfere — a long-but-finite
// task should not deplete the agent-crash budget, and a flapping cluster
// should not deplete this one. Reset by cleanup on terminal transitions.
// See issue #298.
const timeoutsKey = "timeouts"

// oomRetriesKey is the per-issue meta key counting how many times the loop
// runner has re-dispatched the worker after an out-of-memory kill (the worker
// container exited 137 with reason OOMKilled). Separate from restartsKey
// (process crashes), infraRetriesKey (worker never started) and timeoutsKey
// (runtime-budget kills) so an OOM does not deplete any of those budgets — the
// same inputs will just OOM again at the same memory limit, so this budget is
// deliberately small. Reset by cleanup on terminal transitions. See issue #1175.
const oomRetriesKey = "oom-retries"

// ciFixAttemptsKey is the per-issue meta key counting how many times the
// acpx session has been resumed to fix a CI failure on the open PR. Separate
// from restartsKey (process crashes) so the two budgets do not interfere.
// Reset by cleanup on terminal transitions.
const ciFixAttemptsKey = "ci-fix-attempts"

// ciPendingSinceKey is the per-issue meta key recording when the current
// "CI on the PR keeps reporting pending" streak began (RFC3339 timestamp).
// Written on the first pending observation inside the CI gate, cleared as
// soon as CI reports any non-pending status (success or failure), and
// cleared by cleanup on terminal transitions. Drives the CI-pending
// watchdog (see pollCIGateOne and prompt.CIPendingTimeout).
const ciPendingSinceKey = "ci-pending-since"

// noCodePRSinceKey is the per-issue meta key recording when the CI gate was
// first observed without an open code PR for the issue (RFC3339 timestamp).
// Written by handleMissingCodePR on the first tick that sees "gate is set,
// no PR for the branch prefix, none recorded either", cleared as soon as a
// PR is discovered by pollCIGateOne (recordCodePR) or the recorded PR
// resolves to merged / closed. Drives the "agent never opened a PR"
// watchdog, which reuses prompt.CIPendingTimeout so a code prompt that
// finishes without pushing a branch does not strand the issue in
// CIGateLabel forever (issue #923).
const noCodePRSinceKey = "no-code-pr-since"

// noCodePRRetriesKey is the per-issue meta key counting how many times the
// no-PR watchdog has re-queued the code phase because a code prompt finished
// without ever opening a PR. On timeout handleNoCodePRTick moves the issue
// back to the code InputLabel for a fresh code run instead of escalating
// immediately, bounded by p.MaxCIFixes so a run that never manages to push
// cannot re-queue forever; once the budget is exhausted it escalates to
// NeedSupervisor (reverting CIGateLabel -> InputLabel so clearing the label
// re-dispatches rather than re-arming the watchdog). Cleared as soon as a PR
// is discovered (recordCodePR) and by cleanup on terminal transitions, but
// deliberately NOT cleared on re-queue — the count must survive across
// re-queues to bound them (issue #1231).
const noCodePRRetriesKey = "no-code-pr-retries"

// noCodePRSupervisorParkedKey is the per-issue meta marker set by pollCIGates
// while a gate issue is skipped for carrying SupervisorLabel. Its presence when
// the no-PR watchdog next runs (SupervisorLabel now gone) means an operator has
// cleared the escalation, which is an explicit "retry now": handleNoCodePRTick
// then re-queues the code phase immediately instead of re-arming and waiting a
// full ciPendingTimeout before the first re-queue. Consumed (deleted) by
// requeueNoCodePR, cleared by pollCIGateOne once a PR is discovered and by
// cleanup on terminal transitions. Scoped to the no-PR path — a genuine
// CI-pending escalation (a PR exists) stays parked in the gate (issue #1233).
const noCodePRSupervisorParkedKey = "no-code-pr-supervisor-parked"

// conflictFixAttemptsKey is the per-issue meta key counting how many times
// the acpx session has been resumed to merge the base branch into the PR
// branch and resolve a conflict. Separate from ciFixAttemptsKey so each
// failure mode has its own bounded budget. Intentionally NOT reset by
// cleanup so the budget accumulates across OutputLabel re-entries — but
// it IS reset whenever pollAutoMerge / pollCIGate observes the PR as
// MergeableYes, because reaching mergeable again proves the previous
// conflict was actually resolved and a new conflict from a later base
// advance deserves its own fresh budget (issue #524).
const conflictFixAttemptsKey = "conflict-fix-attempts"

// mergeFixActiveKey is the per-issue meta marker recording that the
// in-process agent run is a post-PR healing relaunch (CI-fix or
// conflict-fix) rather than a fresh code run. Set by relaunchSession /
// relaunchForCIFix before the issue is moved back to InProcessLabel and
// cleared by cleanup / holdForCI on the next terminal transition. Lets
// start() count the coding lane and the merge-fix lane independently so
// MergeFixConcurrency does not cross-count with the coding Concurrency
// budget (issue #274).
const mergeFixActiveKey = "merge-fix-active"

// unknownMergeabilityCountKey is the per-issue meta key counting how many
// consecutive ticks pollAutoMerge has observed MergeableUnknown for the
// PR. Reset to 0 as soon as mergeability resolves to Yes or No, and by
// cleanup on terminal transitions. Drives the UNKNOWN-mergeability nudge
// (see prompt.MaxUnknownMergeabilityPolls): a PR whose forge-side
// recompute never resolves no longer waits forever.
const unknownMergeabilityCountKey = "unknown-mergeability-count"

// issueUpdateAttemptsKey is the per-issue meta key counting how many times
// the acpx session has been resumed because the user updated the issue
// (title/body/allowlisted comment) between the agent's start and its
// finish. Separate from restartsKey and ciFixAttemptsKey so the three
// failure-mode budgets do not interfere. Reset by cleanup on terminal
// transitions.
const issueUpdateAttemptsKey = "issue-update-attempts"

// prFeedbackAttemptsKey is the per-issue meta key counting how many times
// the acpx session has been resumed to address new PR review comments left
// by an allowlisted user while the issue was in OutputLabel. Intentionally
// NOT reset by cleanup so the budget accumulates across OutputLabel
// re-entries and prevents an infinite feedback loop.
const prFeedbackAttemptsKey = "pr-feedback-attempts"

// prFeedbackLastIDKey is the per-issue meta key storing the maximum
// forges.Comment ID that was forwarded to the agent in the most recent PR
// feedback relaunch. Only comments with a higher ID are forwarded in
// subsequent ticks. Intentionally NOT reset by cleanup so the agent is
// never sent the same PR comment twice across OutputLabel transitions.
const prFeedbackLastIDKey = "pr-feedback-last-id"

// issueFeedbackLastIDKey is the per-issue meta key storing the maximum
// forges.Comment ID on the issue itself that the loop has either forwarded
// or baselined at OutputLabel transition time. Only comments with a higher
// ID are forwarded in subsequent ticks. Mirrors prFeedbackLastIDKey but for
// the issue-comment source (see pollPRFeedbackOne). Intentionally NOT reset
// by cleanup so the agent is never sent the same issue comment twice across
// OutputLabel re-entries. The baseline is written by finishOne / holdForCI
// when the issue enters OutputLabel so pre-existing issue comments (already
// considered by the original run via maybeRedoForUpdate) are not re-fed as
// "new feedback" on the first poll.
const issueFeedbackLastIDKey = "issue-feedback-last-id"

// pendingPlanFeedbackKey is the per-issue meta key carrying — across the
// resumed plan-prompt agent run — the JSON-encoded list of feedback
// comments that triggered the resume. publishPlanPR reads it after the
// revised plan has been written into the issue body so the follow-up
// comment can quote *exactly* the feedback the agent worked on (more
// comments may have arrived in the meantime, and the agent did not see
// those). Written by pollPRFeedbackOne for plan prompts only; deleted by
// publishPlanPR after the comment is posted (or skipped). Issue #516.
const pendingPlanFeedbackKey = "pending-plan-feedback"

// pendingPlanPrevKey is the per-issue meta key carrying — across the
// resumed plan-prompt agent run — the plan-block text that was in the
// issue body when the resume launched. publishPlanPR diffs it against the
// freshly written plan so the follow-up comment can link to a before/after
// view in the AgentLoop Web UI and skip posting when the two are byte-equal
// (a re-emitted plan that did not actually change is not worth announcing).
// Written by pollPRFeedbackOne for plan prompts only; deleted by
// publishPlanPR after the comment is posted (or skipped). Issue #516.
const pendingPlanPrevKey = "pending-plan-prev"

// queuedNextLabelKey is the per-issue meta key carrying an "answer & advance"
// handoff (issue #775): when the user adds the next stage's InputLabel while
// an upstream prompt is still in-process, resolveMultiLoop parks that intent
// here instead of quarantining the issue on the two-loop-label conflict. The
// value is the exact queued InputLabel string. finishOne consults it when the
// upstream run finishes cleanly and hands off directly to the queued label
// instead of the upstream's OutputLabel, then clears the key. Cleared on every
// terminal transition by cleanup so a fresh run never inherits a stale value.
const queuedNextLabelKey = "queued-next-label"

// woundDownStoppedAtKey records when the watchdog stopped a worker that had
// written the wind-down marker but not exited (RFC 3339). finish() waits
// woundDownSettle after it before resuming the session (issue #1440).
const woundDownStoppedAtKey = "wound-down-stopped-at"

// queuedNextLabelAtKey records when queuedNextLabelKey was parked (RFC 3339).
// The parked-queue sweep leaves a queue alone during the tick that parked it,
// so the feedback lane gets a tick to fold the answers in first (issue #1492).
const queuedNextLabelAtKey = "queued-next-label-at"

// planPrevBodyKey is the per-issue meta key holding the plan-block text
// from the revision immediately before the current one, so the Web UI's
// plan-diff page can render a before/after view long after the transient
// pendingPlanPrevKey has been cleared. Written by publishPlanPR just
// before a distinct new plan replaces the previous one; overwritten (not
// appended) on the next revision — only the immediately-prior version is
// kept. Intentionally NOT reset by cleanup so the diff survives label
// transitions. Issue #593.
const planPrevBodyKey = "plan-prev-body"

// codePRNumberKey is the per-issue meta key storing the code PR's number.
// Code PRs are opened by the agent and discovered by FindPRByBranchPrefix.
// The loop persists the number here so the Web UI can link to the PR
// without having to re-query the forge. Intentionally NOT reset by cleanup
// so the link survives the OutputLabel transition that tears down the
// agent's clone.
const codePRNumberKey = "code-pr-number"

// codePRURLKey is the per-issue meta key storing the code PR's HTML URL,
// saved alongside codePRNumberKey for the same reason.
const codePRURLKey = "code-pr-url"

// ciRecoveredClosedKey is the per-issue meta key recording that
// closeRecoveredCIIssue auto-closed this ci-failure issue because its workflow
// went green again; the value is the URL of the run that recovered.
//
// It is the reap-side spare for issue #1490: reconcileCodePRs treats a closed
// owning issue as "the work is moot" and reaps the code PR, which threw away
// three correct fixes in a row when their own green run closed the issue.
// closeRecoveredCIIssue now refuses to close while a fix PR is open, but this
// marker covers the races that guard cannot see — a PR opened moments after the
// close, one not yet stamped with the issue-link block, or a transient forge
// error that let the close through.
//
// Intentionally NOT cleared by cleanup: the marker must outlive the run that
// produced it, because the reconcile that would reap the PR runs on a later tick.
const ciRecoveredClosedKey = "ci-recovered-closed"

// ciRecoveredPRNotedKey is the per-issue meta key holding the number of the
// code PR that has already been told (once) that its owning issue was
// auto-closed as recovered. The spare re-evaluates every tick, so without this
// idempotency key the PR would collect one identical comment per tick.
// Intentionally NOT cleared by cleanup, for the same reason as
// ciRecoveredClosedKey.
const ciRecoveredPRNotedKey = "ci-recovered-pr-noted"

// codePRCIStatusKey is the per-issue meta key holding the last CI verdict
// observed for the recorded code PR ("success", "failure" or "pending" — the
// same tri-state tracker.GetCIStatus returns). Written by the CI-gate and
// auto-merge polls each time they resolve the head SHA's status so the Web
// UI can render a "CI running / green / failed" chip next to the code PR
// link without a live forge round-trip (issue #920). Intentionally NOT reset
// by cleanup so the last-known verdict survives the OutputLabel transition.
const codePRCIStatusKey = "code-pr-ci-status"

// stackParentKey is the per-issue meta key recording the parent issue this
// issue's code PR is stacked on (issue #293). Set by startOne when the
// dependency resolver finds exactly one direct dep with an open PR, used by
// pollAutoMergeOne to recognise a stacked PR without re-parsing the body.
// Intentionally NOT reset by cleanup: the stack relationship survives the
// OutputLabel transition so the merge-order gate and the retarget-on-parent-merge
// path can still find the parent on subsequent ticks.
const stackParentKey = "stack-parent"

// mergeBlockedSHAKey is the per-issue meta key recording the PR head SHA at
// which an auto-merge attempt hit a branch-protection ruleset the loop cannot
// satisfy on its own (a 405 rule violation — issue #970). While the stored SHA
// still matches the PR head, pollAutoMerge skips the doomed re-merge and keeps
// the PR flagged for a human; a new commit (or a branch update) changes the
// head SHA, clears the block and lets the loop retry the merge once. Cleared on
// a successful merge and by cleanup on terminal transitions.
const mergeBlockedSHAKey = "merge-blocked-sha"

// retargetAttemptsKey is the per-issue meta key counting how many times the
// loop has tried (and failed) to UpdatePRBase a stacked PR back to the
// configured base branch after its parent merged. Bounded so a forge that
// keeps rejecting the edit cannot thrash forever — at the cap the issue is
// escalated to NeedSupervisor.
const retargetAttemptsKey = "retarget-attempts"

// maxRetargetAttempts caps the retarget budget. Three tries is enough to ride
// out a transient forge error but small enough that a permanent rejection
// (e.g. branch protection forbidding the new base) escalates promptly.
const maxRetargetAttempts = 3

// authNotifiedCredsKey is the per-issue meta key recording the auth episode
// (the credentials fingerprint, see authEpisode) the issue was most recently
// notified about. It is the idempotency key for the auth-hold park comment.
//
// The until-timestamp cannot serve that role here (issue #799): an auth hold
// re-arms its backstop every time it elapses, the loop retries into the same
// broken credentials, and a rolling until-time makes every retry look like a
// fresh event — one identical "needs re-authentication" comment every ~35
// minutes for as long as nobody reconnects. The fingerprint does not roll: it
// changes only when the credentials are actually replaced, which is exactly
// the boundary between one auth event and the next. Intentionally NOT reset
// by cleanup: a harmless stale value costs nothing and the next auth event
// will overwrite it.
const authNotifiedCredsKey = "auth-notified-creds"

// manualRestartPendingKey is the per-issue meta marker recording that this
// issue was escalated to NeedSupervisor by a pre-#662 fail(), which left the
// *-in-process label in place alongside NeedSupervisor. adoptManualRestart
// consumes it on the next tick when the issue is observed on *-in-process
// without a live lock and without NeedSupervisor — the "supervisor cleared
// the block" state — and reverts the label to the matching InputLabel so
// start() picks up a fresh run (issue #515).
//
// The current fail() (issue #662) reverts *-in-process to InputLabel at
// escalation time, so new escalations no longer write this marker and the
// consumer path only fires on issues escalated before the #662 rollout.
// Intentionally NOT touched by cleanup: the marker is consumed by
// adoptManualRestart itself, and a stale value is harmless because the pass
// also checks the actual label state.
const manualRestartPendingKey = "manual-restart-pending"

// crashSignatureKey is the per-issue meta key storing a short hash of the
// stderr tail of the most recent crash. maybeRestart compares the new
// crash's signature against this key to detect a "same crash N times in a
// row" loop and escalate early instead of silently burning the entire
// MaxRestarts budget on an unrecoverable error (issue #515). Reset by
// cleanup on terminal transitions so a new run starts from a clean slate.
const crashSignatureKey = "crash-signature"

// mentionLastIDKey is the per-issue meta key storing the maximum
// forges.Comment ID that scanMentions has already considered on this issue.
// Only comments with a higher ID are examined on subsequent ticks so a
// mention is answered (or refused) exactly once. Intentionally NOT reset by
// cleanup — the answer lane is independent of the label state machine.
const mentionLastIDKey = "mention-last-id"

// pendingMentionKey is the per-issue meta key carrying — across the
// dispatched answer-agent run — the JSON-encoded question payload the agent
// should address. Written by scanMentions before dispatch, consumed by
// finalizeAnswerRun after the agent's final message has been posted.
const pendingMentionKey = "pending-mention"

// mentionBodyHashKey is the per-issue meta key storing the SHA-256 hash of
// the issue body the last time scanMentions handled a body-level mention.
// A subsequent tick handles the body again only when its hash differs, so
// an edited body with a new mention re-triggers the answer lane while a
// steady-state body does not. Distinct from mentionLastIDKey because the
// body has no comment ID.
const mentionBodyHashKey = "mention-body-hash"

// answerRunLockName is the file inside metaDir that holds the lock for an
// in-flight answer agent (see internal/loop/mentions.go). Kept separate from
// agent.lock so the answer lane is fully independent of the label state
// machine.
const answerRunLockName = "answer.lock"

// sameCrashStreakKey is the per-issue meta key counting how many consecutive
// crashes shared the signature stored in crashSignatureKey. Reset to "1" on
// a fresh signature and to 0 by cleanup on terminal transitions.
const sameCrashStreakKey = "same-crash-streak"

// maxSameCrashStreak is the streak at which maybeRestart stops burning the
// restart budget on an unrecoverable crash that keeps repeating. Two
// consecutive identical crashes are enough evidence: the first restart is a
// fair retry (it could have been a transient blip), the second confirms the
// crash is deterministic and that further restarts would just hit the same
// error.
const maxSameCrashStreak = 2

// liveLock is one per-issue agent lock whose owner process is currently alive.
type liveLock struct {
	number int
	info   lock.Info
	// prompt is the prompt name recorded at start time, or "" for a lock
	// written before promptKey was persisted (pre-upgrade).
	prompt string
}

// listLiveLocks scans IssuesDir for NNNN.meta/agent.lock files whose owner
// process is currently alive. It is the primitive that lets reconcile detect
// orphan agents independently of any tracker query.
func (r *Runner) listLiveLocks() ([]liveLock, error) {
	entries, err := os.ReadDir(r.IssuesDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []liveLock
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		n, ok := metaDirNumber(e.Name())
		if !ok {
			continue
		}
		lockPath := r.lockPath(n)
		if fi, err := os.Stat(lockPath); err == nil {
			if time.Since(fi.ModTime()) < 30*time.Second {
				continue
			}
		}
		info, live, err := r.isHeldLive(lockPath)
		if err != nil {
			return nil, err
		}
		if !live {
			continue
		}
		prompt, _, err := r.store(n).Get(promptKey)
		if err != nil {
			return nil, err
		}
		out = append(out, liveLock{number: n, info: info, prompt: prompt})
	}
	return out, nil
}

// metaDirNumber extracts NNNN from a "NNNN.meta" directory name. The bool is
// false for any other name (so non-meta entries are ignored).
func metaDirNumber(name string) (int, bool) {
	if !strings.HasSuffix(name, metaSuffix) {
		return 0, false
	}
	n, err := strconv.Atoi(strings.TrimSuffix(name, metaSuffix))
	if err != nil {
		return 0, false
	}
	return n, true
}
