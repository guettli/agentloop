package loop

import (
	"log/slog"
	"sort"

	"github.com/guettli/agentloop/internal/metrics"
)

// tickStats accumulates the counters emitted as a single structured summary
// line at the end of each Runner.Run. Each Runner.Run gets a fresh value, so a
// pointer field on Runner is safe (Run is single-threaded for a given Runner).
type tickStats struct {
	// inputs maps each prompt's InputLabel to the number of issues that were
	// observed carrying it during start(). It is keyed by the label string
	// (not the prompt name) so the log line is greppable for a specific label.
	inputs map[string]int

	// repoTriggerOnly marks a tick that ran only the repo-triggered-job scan
	// (a push wake, issue #1224). Every other counter is 0 on such a tick
	// because the lanes were skipped, not because they were empty — the log
	// line says so rather than leaving the two indistinguishable.
	repoTriggerOnly bool

	// chatFinalizeOnly marks a tick that ran only the repo-chat sweep to append
	// a finished run's reply (a worker-completion wake, issue #1295). Like
	// repoTriggerOnly, every other counter is 0 because the lanes were skipped,
	// not because they were empty.
	chatFinalizeOnly bool

	// started counts agents successfully launched this tick (acpx.Start
	// returned without error). watchStartup-detected early crashes therefore
	// appear as both started and finished_fail.
	started int

	// finishedOK / finishedFail count agents whose run was completed (lock
	// stale) this tick, by outcome.
	finishedOK   int
	finishedFail int

	// orphans counts issues moved to NeedSupervisor by reconcile (the
	// InProcessLabel was removed externally) plus orphans whose issue was
	// deleted from the tracker while the agent was running.
	orphans int

	// hung counts issues moved to NeedSupervisor by the watchdog (a live
	// agent whose run exceeded the prompt's Timeout).
	hung int

	// woundDownNotExited counts workers the watchdog found past their budget
	// that had already written the wind-down marker but not exited. They are
	// stopped and later resumed as timeouts, not escalated as hung (#1440).
	woundDownNotExited int

	// quarantined counts multi-loop-label issues moved to NeedSupervisor by
	// resolveMultiLoop (genuinely ambiguous state).
	quarantined int

	// autoCleaned counts multi-loop-label issues whose only ambiguity was a
	// stale OutputLabel and that resolveMultiLoop fixed in place.
	autoCleaned int

	// queuedTransition counts multi-loop-label issues whose second label was
	// the next stage's InputLabel added while an upstream prompt was still
	// in-process (issue #775): resolveMultiLoop queued the handoff instead of
	// quarantining.
	queuedTransition int

	// labelRescued counts loop/* moves that honoured a label added while the
	// tick was already in flight instead of erasing it (issue #1492): the
	// finish-boundary rescue in finishOne and the deadlock sweep that applies a
	// parked queue when no run is left to apply it.
	labelRescued int

	// labelDropNoted counts loop/* labels a move dropped that could not be
	// queued (nobody's InputLabel) and that were therefore named in a comment,
	// so a silent drop never leaves an issue looking finished (issue #1492).
	labelDropNoted int

	// ciHeld counts successful agent runs moved to a prompt's CIGateLabel
	// instead of straight to OutputLabel this tick.
	ciHeld int

	// ciPassed / ciFailed count CI-gate decisions made by pollCIGateOne this
	// tick: pass moves the issue to OutputLabel, fail either relaunches the
	// session (ciRelaunched++) or escalates to NeedSupervisor.
	ciPassed     int
	ciFailed     int
	ciRelaunched int

	// ciPendingTimedOut counts issues escalated to NeedSupervisor by the
	// CI-pending watchdog this tick: CI on the PR kept reporting pending past
	// the prompt's CIPendingTimeout with no workflow running, or a workflow
	// kept running past ciRunningTimeout (#1574; the comment says which).
	ciPendingTimedOut int

	// codePRClosed counts issues escalated to NeedSupervisor this tick
	// because their recorded code PR was closed without merging, leaving the
	// CI gate with nothing left to wait for (issue #458).
	codePRClosed int

	// noCodePRTimedOut counts issues escalated to NeedSupervisor this tick
	// because the CI gate stayed set for longer than CIPendingTimeout without
	// the agent ever opening a code PR — e.g. the code prompt finished but
	// forgot to push the branch (issue #923).
	noCodePRTimedOut int

	// noCodePRRequeued counts issues whose code phase was automatically
	// re-queued this tick (moved back to InputLabel for a fresh code run)
	// because the code prompt finished without opening a PR and the no-PR
	// retry budget was not yet exhausted (issue #1231).
	noCodePRRequeued int

	// supervisorNotified counts NeedSupervisor issues for which a notification
	// was sent this tick (deduped against supervisorNotifiedKey).
	supervisorNotified int

	// needSupervisor is the number of OPEN issues observed carrying
	// SupervisorLabel this tick. Unlike supervisorNotified it is a level, not a
	// delta: it feeds the agentloop_issues_need_supervisor gauge so Alertmanager
	// can page while any escalation is outstanding (see docs/alerting).
	//
	// Open-only is load-bearing. It used to count closed issues too, so the gauge
	// never returned to zero and an alert on it would fire permanently (#1474).
	needSupervisor int
	// needSupervisorKnown is set once needSupervisor was measured this tick; a
	// failed listing leaves it false so the gauge is not reset to 0 (#1478).
	needSupervisorKnown bool

	// supervisorRepliesPosted counts NeedSupervisor issues for which the
	// one-time explanatory reply was posted this tick because an allowlisted
	// human left a new comment on the escalation (see pollSupervisorFeedback).
	supervisorRepliesPosted int

	// issueUpdated counts successful agent runs that were resumed because
	// the user updated the issue between the agent's start and its
	// finish (see maybeRedoForUpdate).
	issueUpdated int

	// prFeedbackRelaunched counts agent sessions resumed to address new
	// PR review comments from an allowlisted user while the issue was in
	// OutputLabel (see pollPRFeedback).
	prFeedbackRelaunched int

	// ciWorkflowIssuesCreated counts CI-failure tracking issues opened by
	// checkCIWorkflows this tick (after deduplication against existing
	// open issues carrying CIFailureLabel).
	ciWorkflowIssuesCreated int

	// upstreamSyncIssuesCreated counts fork-sync tracking issues opened by
	// checkUpstreamSync this tick — now only the merge-conflict fallback
	// (guettli/agentloop#1370, #1390).
	upstreamSyncIssuesCreated int

	// upstreamSyncPRsOpened counts fork-sync PRs agentloop opened this tick by
	// merging upstream itself (the clean path, guettli/agentloop#1390).
	upstreamSyncPRsOpened int

	// ciWorkflowIssuesClosed counts CI-failure tracking issues closed by
	// checkCIWorkflows this tick because the workflow's most-recent run went
	// green again — the mirror of ciWorkflowIssuesCreated (issue #988).
	ciWorkflowIssuesClosed int

	// ciWorkflowRerunsTriggered counts first-attempt CI failures for which
	// checkCIWorkflows re-ran the failed jobs this tick instead of filing
	// an issue (issue #830). The rerun lets a transient failure pass
	// silently on the next tick without burning an agent run.
	ciWorkflowRerunsTriggered int

	// ciWorkflowFlakesRecovered counts successful re-runs observed by
	// checkCIWorkflows this tick (run_attempt >= 2, conclusion success):
	// the previous attempt failed but the retry passed, so no issue is
	// filed. Surfaced in the tick log so a workflow that keeps needing
	// a re-run stays visible even though each instance is swallowed.
	ciWorkflowFlakesRecovered int

	// rateLimited counts agent runs that hit the Anthropic quota and
	// parked the loop in cooldown instead of escalating to NeedSupervisor
	// (see finishOne, rateLimitWait).
	rateLimited int

	// authHold counts agent runs that failed with a genuine Claude re-auth
	// error (a 401 / authentication_failed — the subscription token is expired
	// or revoked) and parked the loop in cooldown instead of escalating to
	// NeedSupervisor. The cooldown is released once the credentials on disk
	// actually change, so a Web UI reconnect resumes parked issues without
	// waiting for the timed backstop (issues #733, #794).
	//
	// A non-zero value here means the credential really is being rejected. It
	// must never be reachable from acpx's "agent needs reconnect" session
	// banner, which is printed on every run and means nothing (issue #801) —
	// see agent.authErrorRE.
	authHold int

	// modelProxyHold counts runs that failed because the model provider
	// refused MODEL_PROXY_API_KEY or reported no credit, and parked the loop
	// in a model-proxy hold (#1591).
	modelProxyHold int

	// waiting counts InputLabel issues that were skipped this tick because
	// at least one declared dependency (a "Depends on #N" line in the issue
	// body) is still open or unreachable.
	waiting int

	// skipped counts InputLabel issues that start() declined to dispatch this
	// tick because they failed an eligibility check (author not in the
	// usernames allowlist, an excluded label, loop cooldown, per-issue
	// infra-retry backoff, an already-live lock, or the per-issue rate limit).
	// Without it a loop that is deliberately skipping every input issue is
	// indistinguishable from a hung loop in the tick summary. Distinct from
	// waiting, which is reserved for the dependency case.
	skipped int

	// idleAlerted counts "pushme" idle warnings emitted this tick (see
	// checkIdle). Bounded at 1 by the dedup in checkIdle, but logged as an
	// int so the counter stays consistent with the rest of tickStats.
	idleAlerted int

	// stuckAlerted counts stuck-loop warnings emitted this tick (see
	// checkStuck): inputs were visible but no agent started and no other
	// counter (skipped/waiting/rateLimited/cooldown) explained the zero for
	// at least StuckAlertWindow. Bounded at 1 by the dedup in checkStuck.
	// Distinct from idleAlerted so an operator can tell "loop is silent and
	// there is no work labelled" apart from "work is labelled and the loop
	// is failing to dispatch it" in the per-tick summary (issue #390).
	stuckAlerted int

	// merged counts pull requests merged by pollAutoMerge this tick (the
	// per-PR `automerge` marker was present and the PR was CI-green,
	// mergeable and up to date).
	merged int

	// mergeConflictFixes counts agent sessions resumed by pollAutoMerge
	// this tick to merge the base branch into a PR branch and resolve a
	// conflict.
	mergeConflictFixes int

	// waitingForReview counts review-mode PRs (auto-merge marker absent)
	// that pollAutoMerge flagged as ready for human review this tick by
	// setting WaitingForReviewLabel.
	waitingForReview int

	// infraRetried counts agent runs whose worker Pod failed before the
	// agent could run (ImagePullBackOff, FailedMount, DeadlineExceeded
	// before start, Evicted, Unschedulable) and that the loop runner
	// re-queued for another dispatch with backoff instead of escalating
	// to NeedSupervisor (issue #216).
	infraRetried int

	// infraEscalated counts agent runs whose infra retry budget was
	// exhausted and that the loop runner therefore escalated to
	// NeedSupervisor. Distinct from finishedFail so an operator can
	// distinguish cluster-side failures from agent-side ones in the
	// per-tick summary.
	infraEscalated int

	// capacityWaited counts agent runs whose worker Pod the scheduler could
	// not place, and that the loop runner therefore put back in the input
	// queue behind a short backoff. Distinct from infraRetried because no
	// budget is consumed and the issue is never escalated: a non-zero value
	// here means the cluster is full, not that anything is broken
	// (issue #1086).
	capacityWaited int

	// timedOut counts agent runs whose worker container ran but was killed
	// mid-flight by the Job's activeDeadlineSeconds (Kubernetes SIGTERM
	// after the deadline elapsed). Includes both resumed runs (the same
	// acpx session was relaunched against its MaxTimeouts budget) and
	// budget-exhausted escalations to NeedSupervisor. Distinct from
	// finishedFail so a long-but-finite task is not confused with a
	// genuine agent failure in the per-tick summary (issue #298).
	timedOut int

	// oomRetried counts agent runs whose worker container was OOM-killed
	// (exit 137, reason OOMKilled) and that the loop runner re-queued for one
	// bounded re-dispatch with backoff instead of looping on the agent-restart
	// budget (issue #1175).
	oomRetried int

	// oomEscalated counts agent runs whose OOM-retry budget was exhausted and
	// that the loop runner therefore escalated to NeedSupervisor with a
	// "raise the worker memory limit or reduce the task" note. Distinct from
	// finishedFail so an operator can tell a memory-sizing problem from an
	// agent-side failure in the per-tick summary (issue #1175).
	oomEscalated int

	// costCapped counts issues escalated to NeedSupervisor this tick because
	// their cumulative estimated spend reached the per-issue cost cap
	// (config.MaxIssueCostUSD). Distinct from finishedFail so an operator can
	// tell a budget-exhaustion park from an agent-side failure in the per-tick
	// summary (issue #976).
	costCapped int

	// reviewApproved / reviewChangesRequested / reviewCyclesExhausted count
	// the verdicts a ReviewsPR prompt reached this tick (issue #1373):
	// approvals that advanced the issue to the coding prompt's terminal
	// state, hand-backs that re-queued the coding agent with findings, and
	// escalations because the two agents used up the cycle budget without
	// converging. Separated so an operator can see at a glance whether the
	// review step is catching defects or just burning code+CI cycles.
	reviewApproved         int
	reviewChangesRequested int
	reviewCyclesExhausted  int

	// reviewerHeld counts review runs whose agent could not start at all —
	// ensureSession failed, or the workspace/queue preflight failed — and that
	// parked the review lane instead of escalating the issue (issue #1411). A
	// park armed without a failing run (a review prompt whose tool: stopped
	// resolving, caught before dispatch) is not counted here: it recurs every
	// tick, and this is a count of runs. Deliberately NOT finishedFail: the
	// whole point of the park is that a broken reviewer is one fleet-level
	// fault, not N per-issue ones, and a counter that mixed it with real
	// review failures would hide exactly the distinction the issue was about.
	//
	// reviewerHeldSkipped counts issues start() left queued at the review input
	// label this tick because the lane was already parked. A non-zero value with
	// reviewerHeld == 0 is the steady state of a park: nothing new broke, work is
	// visibly waiting behind one named fault.
	reviewerHeld        int
	reviewerHeldSkipped int

	// probeHeld counts runs that failed the repo's capability probe and paused
	// the loop instead of spending the issue's infra budget (issue #1481);
	// probeHoldActive is the end-of-tick level that feeds the
	// agentloop_probe_hold gauge, reviewerHoldActive's twin.
	probeHeld       int
	probeHoldActive int

	// autoMergeUnreviewed counts open, CI-green, opted-in PRs auto-merge
	// declined this tick because no review approval is recorded for the issue
	// (issue #1411). A non-zero value is not an error — it is the gate doing its
	// job — but a value that stays non-zero means a PR is waiting on a human.
	autoMergeUnreviewed int

	// reviewerHoldActive is 1 when the review lane is parked at the END of the
	// tick, 0 otherwise. A level, not a delta, for the same reason
	// needSupervisor is one: it feeds the agentloop_reviewer_hold gauge, which
	// is the only alertable signal a park produces — the park's whole point is
	// that it does not escalate.
	reviewerHoldActive int

	// codePRsReaped counts orphan code PRs the loop runner closed this
	// tick because their owning issue is closed or has been deleted from
	// the tracker (see reconcileCodePRs).
	codePRsReaped int

	// codePRsSparedRecovered counts code PRs reconcileCodePRs declined to
	// reap this tick because their owning ci-failure issue was auto-closed
	// as "CI is green again" while the PR was open (see
	// ciRecoveredClosedKey). A non-zero value means a fix PR is waiting on
	// a human rather than having been thrown away (issue #1490).
	codePRsSparedRecovered int

	// stackRetargeted counts stacked-PR retargets performed by
	// retargetStaleStackedPR this tick (issue #293): a child PR whose
	// parent branch is no longer attached to an open PR was moved back
	// to the configured base branch.
	stackRetargeted int

	// forgeRateLimited counts forge API rate-limit responses observed by
	// the poll loops (pollAutoMerge, pollCIGates) this tick. Each hit
	// short-circuits the rest of that prompt's issues and lets the next
	// tick try again — no tick error, no budget burned (issue #296).
	forgeRateLimited int

	// cooldownSkipLogged records that this tick already logged the
	// loop-global cooldown skip reason once. A fleet cooldown (Claude auth
	// hold, Anthropic quota) skips every input issue for the same reason, so
	// without this the log fills with one identical line per skipped issue and
	// buries the actual cause. The per-issue skip is still counted; only the
	// log line is deduped to once per loop-tick.
	cooldownSkipLogged bool
}

func newTickStats() *tickStats {
	return &tickStats{inputs: map[string]int{}}
}

// log emits the one-line structured summary for one loop's tick. Keys are
// stable so the leader Pod's log can be grepped for, e.g., `input.loop/plan=`
// to see how many issues that prompt saw on each tick.
func (s *tickStats) log(loopName string) {
	attrs := []any{"component", "loop", "loop", loopName}
	// A push-woken tick runs only the repo-trigger scan, so every counter
	// below reads 0 for a reason that is not "nothing to do" (issue #1224).
	// Without this key an input.<label>=0 on a narrowed tick is
	// indistinguishable from an empty queue on a full one.
	if s.repoTriggerOnly {
		attrs = append(attrs, "repo_trigger_only", true)
	}
	if s.chatFinalizeOnly {
		attrs = append(attrs, "chat_finalize_only", true)
	}

	keys := make([]string, 0, len(s.inputs))
	for k := range s.inputs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		attrs = append(attrs, "input."+k, s.inputs[k])
	}

	attrs = append(attrs,
		"started", s.started,
		"finished_ok", s.finishedOK,
		"finished_fail", s.finishedFail,
		"orphans", s.orphans,
		"hung", s.hung,
		"wound_down_not_exited", s.woundDownNotExited,
		"quarantined", s.quarantined,
		"auto_cleaned", s.autoCleaned,
		"queued_transition", s.queuedTransition,
		"label_rescued", s.labelRescued,
		"label_drop_noted", s.labelDropNoted,
		"ci_held", s.ciHeld,
		"ci_passed", s.ciPassed,
		"ci_failed", s.ciFailed,
		"ci_relaunched", s.ciRelaunched,
		"ci_pending_timed_out", s.ciPendingTimedOut,
		"code_pr_closed", s.codePRClosed,
		"no_code_pr_timed_out", s.noCodePRTimedOut,
		"no_code_pr_requeued", s.noCodePRRequeued,
		"supervisor_notified", s.supervisorNotified,
		"need_supervisor", s.needSupervisor,
		"supervisor_replies", s.supervisorRepliesPosted,
		"issue_updated", s.issueUpdated,
		"pr_feedback", s.prFeedbackRelaunched,
		"ci_workflow_issues_created", s.ciWorkflowIssuesCreated,
		"upstream_sync_issues_created", s.upstreamSyncIssuesCreated,
		"upstream_sync_prs_opened", s.upstreamSyncPRsOpened,
		"ci_workflow_issues_closed", s.ciWorkflowIssuesClosed,
		"ci_workflow_reruns_triggered", s.ciWorkflowRerunsTriggered,
		"ci_workflow_flakes_recovered", s.ciWorkflowFlakesRecovered,
		"rate_limited", s.rateLimited,
		"auth_hold", s.authHold,
		"model_proxy_hold", s.modelProxyHold,
		"waiting", s.waiting,
		"skipped", s.skipped,
		"idle_alerted", s.idleAlerted,
		"stuck_alerted", s.stuckAlerted,
		"merged", s.merged,
		"merge_conflict_fixes", s.mergeConflictFixes,
		"waiting_for_review", s.waitingForReview,
		"infra_retried", s.infraRetried,
		"infra_escalated", s.infraEscalated,
		"capacity_waited", s.capacityWaited,
		"timed_out", s.timedOut,
		"oom_retried", s.oomRetried,
		"oom_escalated", s.oomEscalated,
		"cost_capped", s.costCapped,
		"review_approved", s.reviewApproved,
		"review_changes_requested", s.reviewChangesRequested,
		"review_cycles_exhausted", s.reviewCyclesExhausted,
		"reviewer_held", s.reviewerHeld,
		"reviewer_held_skipped", s.reviewerHeldSkipped,
		"reviewer_hold_active", s.reviewerHoldActive,
		"probe_held", s.probeHeld,
		"probe_hold_active", s.probeHoldActive,
		"automerge_unreviewed", s.autoMergeUnreviewed,
		"code_prs_reaped", s.codePRsReaped,
		"code_prs_spared_recovered", s.codePRsSparedRecovered,
		"stack_retargeted", s.stackRetargeted,
		"forge_rate_limited", s.forgeRateLimited)

	slog.Info("tick", attrs...)
}

// snapshot returns the counters in the package-public metrics.Snapshot shape so
// the runner can hand them to a metrics.Registry without exporting tickStats'
// unexported fields. The returned Inputs map is a fresh copy.
func (s *tickStats) snapshot() metrics.Snapshot {
	inputs := make(map[string]int, len(s.inputs))
	for k, v := range s.inputs {
		inputs[k] = v
	}
	return metrics.Snapshot{
		Started:                   s.started,
		FinishedOK:                s.finishedOK,
		FinishedFail:              s.finishedFail,
		Orphans:                   s.orphans,
		Hung:                      s.hung,
		Quarantined:               s.quarantined,
		AutoCleaned:               s.autoCleaned,
		QueuedTransition:          s.queuedTransition,
		CIHeld:                    s.ciHeld,
		CIPassed:                  s.ciPassed,
		CIFailed:                  s.ciFailed,
		CIRelaunched:              s.ciRelaunched,
		CIPendingTimedOut:         s.ciPendingTimedOut,
		CodePRClosed:              s.codePRClosed,
		NoCodePRTimedOut:          s.noCodePRTimedOut,
		SupervisorNotified:        s.supervisorNotified,
		IssuesNeedSupervisor:      s.needSupervisor,
		IssuesNeedSupervisorKnown: s.needSupervisorKnown,
		IssueUpdated:              s.issueUpdated,
		PRFeedbackRelaunched:      s.prFeedbackRelaunched,
		CIWorkflowIssuesCreated:   s.ciWorkflowIssuesCreated,
		CIWorkflowIssuesClosed:    s.ciWorkflowIssuesClosed,
		CIWorkflowRerunsTriggered: s.ciWorkflowRerunsTriggered,
		CIWorkflowFlakesRecovered: s.ciWorkflowFlakesRecovered,
		RateLimited:               s.rateLimited,
		AuthHold:                  s.authHold,
		ModelProxyHold:            s.modelProxyHold,
		Waiting:                   s.waiting,
		Skipped:                   s.skipped,
		IdleAlerted:               s.idleAlerted,
		StuckAlerted:              s.stuckAlerted,
		Merged:                    s.merged,
		MergeConflictFixes:        s.mergeConflictFixes,
		WaitingForReview:          s.waitingForReview,
		InfraRetried:              s.infraRetried,
		InfraEscalated:            s.infraEscalated,
		CapacityWaited:            s.capacityWaited,
		TimedOut:                  s.timedOut,
		OOMRetried:                s.oomRetried,
		OOMEscalated:              s.oomEscalated,
		CodePRsReaped:             s.codePRsReaped,
		CodePRsSparedRecovered:    s.codePRsSparedRecovered,
		StackRetargeted:           s.stackRetargeted,
		ForgeRateLimited:          s.forgeRateLimited,
		ReviewerHeld:              s.reviewerHeld,
		ReviewerHeldSkipped:       s.reviewerHeldSkipped,
		ReviewerHold:              s.reviewerHoldActive,
		ProbeHeld:                 s.probeHeld,
		ProbeHold:                 s.probeHoldActive,
		AutoMergeUnreviewed:       s.autoMergeUnreviewed,
		Inputs:                    inputs,
	}
}
