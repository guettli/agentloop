// Package metrics exposes agentloop's per-tick counters in Prometheus text
// exposition format and as an in-memory snapshot the Web UI dashboard renders.
//
// The registry is process-local: counters accumulate from the first tick after
// start and reset to zero on restart. Prometheus scrapers handle the reset
// transparently via rate() / increase(); persistence would add complexity for
// no operational gain.
//
// Counters mirror the fields of internal/loop's tickStats (every per-tick
// counter, plus per-prompt input-label counts). The package keeps the field
// list in one place — the `counters` slice — so adding a new counter is a
// one-line change here plus the matching field on Snapshot.
package metrics

import (
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/guettli/agentloop/internal/buildinfo"
	"github.com/guettli/agentloop/internal/forgeapi"
)

// Snapshot is the per-tick delta the loop hands to the registry at the end of
// each Runner.Run. It mirrors the unexported tickStats fields one-for-one so
// the metrics package never depends on internal/loop.
type Snapshot struct {
	Started                 int
	FinishedOK              int
	FinishedFail            int
	Orphans                 int
	Hung                    int
	Quarantined             int
	AutoCleaned             int
	CIHeld                  int
	CIPassed                int
	CIFailed                int
	CIRelaunched            int
	CIPendingTimedOut       int
	CodePRClosed            int
	SupervisorNotified      int
	IssueUpdated            int
	PRFeedbackRelaunched    int
	CIWorkflowIssuesCreated int
	RateLimited             int
	AuthHold                int
	Waiting                 int
	Skipped                 int
	IdleAlerted             int
	StuckAlerted            int
	Merged                  int
	MergeConflictFixes      int
	WaitingForReview        int
	InfraRetried            int
	InfraEscalated          int
	TimedOut                int
	CodePRsReaped           int
	StackRetargeted         int
	ForgeRateLimited        int

	// Inputs maps each prompt's InputLabel to the number of issues that were
	// observed carrying it during the tick.
	Inputs map[string]int
}

// counterSpec describes one Prometheus counter exposed by the registry. Keeping
// the field list in one slice means adding a new counter is one line here plus
// the matching field on Snapshot.
type counterSpec struct {
	name string
	help string
	get  func(s Snapshot) int
}

var counters = []counterSpec{
	{"agentloop_tick_started_total", "Total number of agent runs started.", func(s Snapshot) int { return s.Started }},
	{"agentloop_tick_finished_ok_total", "Total number of agent runs that completed successfully.", func(s Snapshot) int { return s.FinishedOK }},
	{"agentloop_tick_finished_fail_total", "Total number of agent runs that completed with a failure.", func(s Snapshot) int { return s.FinishedFail }},
	{"agentloop_tick_orphans_total", "Total number of orphan agents detected by reconcile.", func(s Snapshot) int { return s.Orphans }},
	{"agentloop_tick_hung_total", "Total number of hung agent runs killed by the watchdog.", func(s Snapshot) int { return s.Hung }},
	{"agentloop_tick_quarantined_total", "Total number of multi-loop-label issues quarantined to NeedSupervisor.", func(s Snapshot) int { return s.Quarantined }},
	{"agentloop_tick_auto_cleaned_total", "Total number of multi-loop-label issues auto-cleaned in place.", func(s Snapshot) int { return s.AutoCleaned }},
	{"agentloop_tick_ci_held_total", "Total number of successful runs moved to a prompt's CIGateLabel.", func(s Snapshot) int { return s.CIHeld }},
	{"agentloop_tick_ci_passed_total", "Total number of CI-gate passes.", func(s Snapshot) int { return s.CIPassed }},
	{"agentloop_tick_ci_failed_total", "Total number of CI-gate failures.", func(s Snapshot) int { return s.CIFailed }},
	{"agentloop_tick_ci_relaunched_total", "Total number of agent sessions relaunched after CI-gate failure.", func(s Snapshot) int { return s.CIRelaunched }},
	{"agentloop_tick_ci_pending_timed_out_total", "Total number of issues escalated to NeedSupervisor because CI on the PR stayed pending past ciPendingTimeout.", func(s Snapshot) int { return s.CIPendingTimedOut }},
	{"agentloop_tick_code_pr_closed_total", "Total number of issues escalated to NeedSupervisor because their recorded code PR was closed without merging (issue #458).", func(s Snapshot) int { return s.CodePRClosed }},
	{"agentloop_tick_supervisor_notified_total", "Total number of supervisor notifications sent.", func(s Snapshot) int { return s.SupervisorNotified }},
	{"agentloop_tick_issue_updated_total", "Total number of agent runs resumed because the user updated the issue.", func(s Snapshot) int { return s.IssueUpdated }},
	{"agentloop_tick_pr_feedback_total", "Total number of agent sessions resumed to address new PR review feedback.", func(s Snapshot) int { return s.PRFeedbackRelaunched }},
	{"agentloop_tick_ci_workflow_issues_created_total", "Total number of CI-failure tracking issues opened.", func(s Snapshot) int { return s.CIWorkflowIssuesCreated }},
	{"agentloop_tick_rate_limited_total", "Total number of agent runs that hit the Anthropic quota and parked the loop in cooldown.", func(s Snapshot) int { return s.RateLimited }},
	{"agentloop_tick_auth_hold_total", "Total number of agent runs that failed with a Claude re-auth error and parked the loop in cooldown until an operator reconnects (issue #733).", func(s Snapshot) int { return s.AuthHold }},
	{"agentloop_tick_waiting_total", "Total number of input issues skipped because at least one dependency was still open.", func(s Snapshot) int { return s.Waiting }},
	{"agentloop_tick_skipped_total", "Total number of input issues skipped because they failed an eligibility check (author not allowlisted, excluded label, cooldown, infra-retry backoff, live lock, or per-issue rate limit).", func(s Snapshot) int { return s.Skipped }},
	{"agentloop_tick_idle_alerted_total", "Total number of pushme idle warnings emitted.", func(s Snapshot) int { return s.IdleAlerted }},
	{"agentloop_tick_stuck_alerted_total", "Total number of stuck-loop warnings emitted (inputs were visible but no agent started and no other counter explained the zero for at least stuckAlertWindow; issue #390).", func(s Snapshot) int { return s.StuckAlerted }},
	{"agentloop_tick_merged_total", "Total number of PRs merged by pollAutoMerge.", func(s Snapshot) int { return s.Merged }},
	{"agentloop_tick_merge_conflict_fixes_total", "Total number of agent sessions resumed to resolve a PR merge conflict.", func(s Snapshot) int { return s.MergeConflictFixes }},
	{"agentloop_tick_waiting_for_review_total", "Total number of review-mode PRs flagged as ready for human review.", func(s Snapshot) int { return s.WaitingForReview }},
	{"agentloop_tick_infra_retried_total", "Total number of agent runs re-queued for another dispatch after an infrastructure failure.", func(s Snapshot) int { return s.InfraRetried }},
	{"agentloop_tick_infra_escalated_total", "Total number of agent runs escalated to NeedSupervisor after the infra retry budget was exhausted.", func(s Snapshot) int { return s.InfraEscalated }},
	{"agentloop_tick_timed_out_total", "Total number of agent runs whose worker was killed mid-flight by the Job's activeDeadlineSeconds (issue #298): includes both resume-on-timeout and budget-exhausted escalations.", func(s Snapshot) int { return s.TimedOut }},
	{"agentloop_tick_code_prs_reaped_total", "Total number of orphan code PRs closed by the reconciler because their owning issue is closed or missing (issue #311).", func(s Snapshot) int { return s.CodePRsReaped }},
	{"agentloop_tick_stack_retargeted_total", "Total number of stacked PRs retargeted back to the configured base branch after their parent merged or closed.", func(s Snapshot) int { return s.StackRetargeted }},
	{"agentloop_tick_forge_rate_limited_total", "Total number of forge API rate-limit responses observed by the poll loops (issue #296).", func(s Snapshot) int { return s.ForgeRateLimited }},
}

// loopState carries the cumulative counters for one loop plus the
// process-level tick stats (count, errors, last finish time and duration).
type loopState struct {
	totals   map[string]uint64
	inputs   map[string]uint64
	ticks    uint64
	errors   uint64
	lastEnd  time.Time
	lastTook time.Duration
}

func newLoopState() *loopState {
	return &loopState{
		totals: make(map[string]uint64, len(counters)),
		inputs: make(map[string]uint64),
	}
}

// Registry is the in-memory metrics store. It is safe for concurrent use.
type Registry struct {
	mu    sync.Mutex
	loops map[string]*loopState

	// forge holds the event-driven forgemirror counters, keyed by the rendered
	// series suffix (metric name + sorted labels). Unlike the per-tick loop
	// counters these are incremented continuously by the Reconciler / mirror,
	// not folded in from a tick Snapshot.
	forge map[string]uint64

	// forgeAPI counts every forge HTTP call observed by forgeapi.Transport
	// (issue #512), keyed by the rendered series suffix so the same map can
	// hold the call counter and the cache counters without splaying into
	// typed maps.
	forgeAPI map[string]uint64

	// webhook counts inbound forge webhook deliveries by the webui receiver,
	// keyed by rendered series suffix: agentloop_webhook_received_total{loop,event}
	// for signature-verified deliveries and agentloop_webhook_rejected_total{reason}
	// for dropped ones. It is the observable signal for webhook health — a flat
	// received series is a silent delivery outage that would strand the mirror.
	webhook map[string]uint64

	// forgeAPIDuration accumulates per-route duration histogram counts. Each
	// key is the bucket series ("agentloop_forge_api_duration_seconds_bucket{…,le=\"X\"}").
	// Sum and Count are tracked separately under their own keys.
	forgeAPIDuration map[string]uint64

	// forgeAPILimits is the live rate-limit gauge keyed by series suffix. A
	// gauge tracks the most recent value, not a sum, so this map is
	// overwritten rather than incremented.
	forgeAPILimits map[string]int64

	// forgeBudgets is the rolling per-minute buckets of forge API calls the
	// Web UI budget dashboard renders as calls/hour + projected exhaustion
	// (issue #632). Buckets older than forgeBudgetWindow are evicted on
	// write.
	forgeBudgets []forgeBudgetBucket

	// nowFn is the clock the forge-budget bucket bookkeeping uses. Tests
	// override it so a rolling window is reproducible without wall-clock
	// waits; a nil value is treated as time.Now.
	nowFn func() time.Time
}

// SetClock overrides the registry's clock. Only forge-budget bookkeeping and
// the ForgeAPIBudgetSnapshot read path consult it; the counter/gauge writes
// stay clock-independent. Passing nil restores time.Now.
func (r *Registry) SetClock(now func() time.Time) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.nowFn = now
	r.mu.Unlock()
}

func (r *Registry) now() time.Time {
	if r.nowFn != nil {
		return r.nowFn()
	}
	return time.Now()
}

// NewRegistry returns a fresh Registry.
func NewRegistry() *Registry {
	return &Registry{
		loops:            make(map[string]*loopState),
		forge:            make(map[string]uint64),
		forgeAPI:         make(map[string]uint64),
		forgeAPIDuration: make(map[string]uint64),
		forgeAPILimits:   make(map[string]int64),
	}
}

// forgemirror counter metric names.
const (
	forgeReconcileMetric      = "forgemirror_reconcile_total"
	forgeReconcileStuckMetric = "forgemirror_reconcile_stuck_total"
	forgeDirtyMarkedMetric    = "forgemirror_dirty_marked_total"
	forgeResyncMetric         = "forgemirror_resync_total"
)

// IncForgeReconcile counts one Reconciler GET outcome ("ok" | "error") for loop.
func (r *Registry) IncForgeReconcile(loop, result string) {
	r.incForge(forgeReconcileMetric + `{loop=` + quoteLabel(loop) + `,result=` + quoteLabel(result) + `}`)
}

// IncForgeReconcileStuck counts one reconcile key crossing a repeated-failure
// milestone for loop (see forgemirror.stuckReconcileMilestone). A non-zero rate
// on this series is the alert that a dirty key is wedged rather than
// transiently failing.
func (r *Registry) IncForgeReconcileStuck(loop string) {
	r.incForge(forgeReconcileStuckMetric + `{loop=` + quoteLabel(loop) + `}`)
}

// IncForgeDirtyMarked counts one resource marked dirty for loop.
func (r *Registry) IncForgeDirtyMarked(loop string) {
	r.incForge(forgeDirtyMarkedMetric + `{loop=` + quoteLabel(loop) + `}`)
}

// IncForgeResync counts one ResyncLists run by trigger ("startup" | "periodic") for loop.
func (r *Registry) IncForgeResync(loop, trigger string) {
	r.incForge(forgeResyncMetric + `{loop=` + quoteLabel(loop) + `,trigger=` + quoteLabel(trigger) + `}`)
}

func (r *Registry) incForge(series string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	if r.forge == nil {
		r.forge = make(map[string]uint64)
	}
	r.forge[series]++
	r.mu.Unlock()
}

// webhook metric names.
const (
	webhookReceivedMetric = "agentloop_webhook_received_total"
	webhookRejectedMetric = "agentloop_webhook_rejected_total"
)

// IncWebhookReceived counts one signature-verified forge webhook delivery for
// loop, labelled by canonical event name (issues, issue_comment, pull_request,
// check_suite, status, ping, …).
func (r *Registry) IncWebhookReceived(loop, event string) {
	r.incWebhook(webhookReceivedMetric + `{loop=` + quoteLabel(loop) + `,event=` + quoteLabel(event) + `}`)
}

// IncWebhookRejected counts one webhook delivery the receiver dropped, labelled
// by reason (disabled, unknown_loop, no_secret, bad_body, too_large,
// unknown_provider, bad_signature, repo_mismatch). A non-zero rate flags a
// misconfigured hook, a secret mismatch, or a spoofed caller.
func (r *Registry) IncWebhookRejected(reason string) {
	r.incWebhook(webhookRejectedMetric + `{reason=` + quoteLabel(reason) + `}`)
}

func (r *Registry) incWebhook(series string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	if r.webhook == nil {
		r.webhook = make(map[string]uint64)
	}
	r.webhook[series]++
	r.mu.Unlock()
}

// ---- forge API instrumentation (issue #512) -------------------------------

// forgeAPI metric names.
const (
	forgeAPICallsMetric         = "agentloop_forge_api_requests_total"
	forgeAPIDurationMetric      = "agentloop_forge_api_duration_seconds"
	forgeAPIRateLimitMetric     = "agentloop_forge_api_ratelimit_remaining"
	forgeAPIRateLimitMaxMetric  = "agentloop_forge_api_ratelimit_limit"
	forgeAPIRateLimitUsedMetric = "agentloop_forge_api_ratelimit_used"
	forgeAPICacheMetric         = "agentloop_forge_api_cache_total"
)

// forgeAPIDurationBuckets is the histogram bucket boundaries (in seconds) for
// per-call latency. Picked to span the realistic spread of GitHub REST calls
// — a few ms for a cached 304 response up to multi-second large list calls —
// while keeping the series count per route bounded.
var forgeAPIDurationBuckets = []float64{
	0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10,
}

var _ forgeapi.Observer = (*Registry)(nil)

// RecordCall implements forgeapi.Observer.
func (r *Registry) RecordCall(c forgeapi.CallEvent) {
	if r == nil {
		return
	}
	status := strconv.Itoa(c.StatusCode)
	if c.StatusCode == 0 {
		status = "error"
	}
	labels := forgeAPICallLabels(c.Loop, c.Op, c.Repo, c.Method, c.Route, status)
	r.mu.Lock()
	if r.forgeAPI == nil {
		r.forgeAPI = make(map[string]uint64)
	}
	r.forgeAPI[forgeAPICallsMetric+labels]++
	r.observeDurationLocked(c.Loop, c.Repo, c.Method, c.Route, c.Duration.Seconds())
	r.recordForgeBudgetCall(c, r.now())
	r.mu.Unlock()
}

// observeDurationLocked increments the histogram buckets, sum and count for
// one call. Must be called with r.mu held.
func (r *Registry) observeDurationLocked(loop, repo, method, route string, sec float64) {
	if r.forgeAPIDuration == nil {
		r.forgeAPIDuration = make(map[string]uint64)
	}
	base := forgeAPIDurationLabels(loop, repo, method, route)
	for _, b := range forgeAPIDurationBuckets {
		if sec <= b {
			key := forgeAPIDurationMetric + "_bucket" + bucketLabel(base, strconv.FormatFloat(b, 'f', -1, 64))
			r.forgeAPIDuration[key]++
		}
	}
	// +Inf bucket always increments.
	r.forgeAPIDuration[forgeAPIDurationMetric+"_bucket"+bucketLabel(base, "+Inf")]++
	r.forgeAPIDuration[forgeAPIDurationMetric+"_count"+base]++
	// Sum is tracked as a uint64 of microseconds to avoid storing a float
	// here; the renderer converts back to seconds.
	r.forgeAPIDuration[forgeAPIDurationMetric+"_sum_micros"+base] += uint64(sec * 1e6)
}

// RecordRateLimit implements forgeapi.Observer.
func (r *Registry) RecordRateLimit(e forgeapi.RateLimitEvent) {
	if r == nil || !e.HasBudget() {
		return
	}
	labels := forgeAPIRateLimitLabels(e.Loop, e.Repo, e.Resource)
	r.mu.Lock()
	if r.forgeAPILimits == nil {
		r.forgeAPILimits = make(map[string]int64)
	}
	r.forgeAPILimits[forgeAPIRateLimitMetric+labels] = e.Remaining
	r.forgeAPILimits[forgeAPIRateLimitMaxMetric+labels] = e.Limit
	r.forgeAPILimits[forgeAPIRateLimitUsedMetric+labels] = e.Used
	r.mu.Unlock()
}

// RecordCache implements forgeapi.Observer.
func (r *Registry) RecordCache(cache, result string) {
	if r == nil {
		return
	}
	labels := `{cache=` + quoteLabel(cache) + `,result=` + quoteLabel(result) + `}`
	r.mu.Lock()
	if r.forgeAPI == nil {
		r.forgeAPI = make(map[string]uint64)
	}
	r.forgeAPI[forgeAPICacheMetric+labels]++
	r.mu.Unlock()
}

func forgeAPICallLabels(loop, op, repo, method, route, status string) string {
	var b strings.Builder
	b.WriteByte('{')
	b.WriteString(`loop=`)
	b.WriteString(quoteLabel(loop))
	b.WriteString(`,op=`)
	b.WriteString(quoteLabel(op))
	b.WriteString(`,repo=`)
	b.WriteString(quoteLabel(repo))
	b.WriteString(`,method=`)
	b.WriteString(quoteLabel(method))
	b.WriteString(`,route=`)
	b.WriteString(quoteLabel(route))
	b.WriteString(`,status=`)
	b.WriteString(quoteLabel(status))
	b.WriteByte('}')
	return b.String()
}

func forgeAPIDurationLabels(loop, repo, method, route string) string {
	var b strings.Builder
	b.WriteByte('{')
	b.WriteString(`loop=`)
	b.WriteString(quoteLabel(loop))
	b.WriteString(`,repo=`)
	b.WriteString(quoteLabel(repo))
	b.WriteString(`,method=`)
	b.WriteString(quoteLabel(method))
	b.WriteString(`,route=`)
	b.WriteString(quoteLabel(route))
	b.WriteByte('}')
	return b.String()
}

func forgeAPIRateLimitLabels(loop, repo, resource string) string {
	var b strings.Builder
	b.WriteByte('{')
	b.WriteString(`loop=`)
	b.WriteString(quoteLabel(loop))
	b.WriteString(`,repo=`)
	b.WriteString(quoteLabel(repo))
	b.WriteString(`,resource=`)
	b.WriteString(quoteLabel(resource))
	b.WriteByte('}')
	return b.String()
}

// bucketLabel rewrites the trailing "}" of base to ",le=\"X\"}" so the
// histogram bucket suffix shares the route/method/loop labels of its parent.
func bucketLabel(base, le string) string {
	if !strings.HasSuffix(base, "}") {
		return base
	}
	return base[:len(base)-1] + `,le=` + quoteLabel(le) + `}`
}

// RecordTick adds one tick's deltas to the cumulative counters for loopName.
// finishedAt is the wall-clock time the tick completed; duration is its
// elapsed time; runErr is the error returned by Runner.Run (nil means the
// tick succeeded).
func (r *Registry) RecordTick(loopName string, snap Snapshot, duration time.Duration, finishedAt time.Time, runErr error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	st, ok := r.loops[loopName]
	if !ok {
		st = newLoopState()
		r.loops[loopName] = st
	}
	for _, c := range counters {
		v := c.get(snap)
		if v > 0 {
			st.totals[c.name] += uint64(v)
		}
	}
	for label, v := range snap.Inputs {
		if v > 0 {
			st.inputs[label] += uint64(v)
		}
	}
	st.ticks++
	if runErr != nil {
		st.errors++
	}
	st.lastEnd = finishedAt
	st.lastTook = duration
}

// LoopSnapshot is the read-only view of one loop's accumulated metrics. The
// Web UI's health panel consumes this so it never has to reach into the
// registry's internals.
type LoopSnapshot struct {
	Loop             string
	Counters         map[string]uint64
	Inputs           map[string]uint64
	Ticks            uint64
	Errors           uint64
	LastTickEnd      time.Time
	LastTickDuration time.Duration
}

// Snapshot returns a stable, sorted slice of per-loop metric snapshots. The
// maps inside each LoopSnapshot are fresh copies so callers cannot mutate the
// registry's state.
func (r *Registry) Snapshot() []LoopSnapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	names := make([]string, 0, len(r.loops))
	for k := range r.loops {
		names = append(names, k)
	}
	sort.Strings(names)
	out := make([]LoopSnapshot, 0, len(names))
	for _, name := range names {
		st := r.loops[name]
		ls := LoopSnapshot{
			Loop:             name,
			Counters:         make(map[string]uint64, len(st.totals)),
			Inputs:           make(map[string]uint64, len(st.inputs)),
			Ticks:            st.ticks,
			Errors:           st.errors,
			LastTickEnd:      st.lastEnd,
			LastTickDuration: st.lastTook,
		}
		for k, v := range st.totals {
			ls.Counters[k] = v
		}
		for k, v := range st.inputs {
			ls.Inputs[k] = v
		}
		out = append(out, ls)
	}
	return out
}

// Render writes the cumulative metrics in Prometheus text exposition format.
// The output is stable: counter names are emitted in declaration order, and
// per-loop label values are sorted alphabetically. The build_info gauge is
// emitted last so a scraper sees the runtime version of the binary serving
// the metrics.
//
// Render buffers into a strings.Builder so the single write at the end is the
// only place a writer error can surface — callers can ignore the return when
// streaming to an http.ResponseWriter (it's already best-effort) or pipe it
// to an io.Discard-style writer.
func (r *Registry) Render(w io.Writer) error {
	snaps := r.Snapshot()
	var b strings.Builder

	for _, c := range counters {
		fmt.Fprintf(&b, "# HELP %s %s\n", c.name, c.help)
		fmt.Fprintf(&b, "# TYPE %s counter\n", c.name)
		for _, s := range snaps {
			v := s.Counters[c.name]
			fmt.Fprintf(&b, "%s{loop=%s} %d\n", c.name, quoteLabel(s.Loop), v)
		}
	}

	// Per-prompt input-label counter. One series per (loop, label).
	b.WriteString("# HELP agentloop_tick_input_total Total number of issues observed carrying a prompt's InputLabel.\n")
	b.WriteString("# TYPE agentloop_tick_input_total counter\n")
	for _, s := range snaps {
		labels := make([]string, 0, len(s.Inputs))
		for k := range s.Inputs {
			labels = append(labels, k)
		}
		sort.Strings(labels)
		for _, label := range labels {
			fmt.Fprintf(&b, "agentloop_tick_input_total{loop=%s,label=%s} %d\n",
				quoteLabel(s.Loop), quoteLabel(label), s.Inputs[label])
		}
	}

	b.WriteString("# HELP agentloop_tick_runs_total Total number of ticks the loop has completed.\n")
	b.WriteString("# TYPE agentloop_tick_runs_total counter\n")
	for _, s := range snaps {
		fmt.Fprintf(&b, "agentloop_tick_runs_total{loop=%s} %d\n", quoteLabel(s.Loop), s.Ticks)
	}

	b.WriteString("# HELP agentloop_tick_errors_total Total number of ticks that returned a non-nil error.\n")
	b.WriteString("# TYPE agentloop_tick_errors_total counter\n")
	for _, s := range snaps {
		fmt.Fprintf(&b, "agentloop_tick_errors_total{loop=%s} %d\n", quoteLabel(s.Loop), s.Errors)
	}

	b.WriteString("# HELP agentloop_tick_duration_seconds Wall-clock duration of the most recent tick, in seconds.\n")
	b.WriteString("# TYPE agentloop_tick_duration_seconds gauge\n")
	for _, s := range snaps {
		fmt.Fprintf(&b, "agentloop_tick_duration_seconds{loop=%s} %s\n",
			quoteLabel(s.Loop), strconv.FormatFloat(s.LastTickDuration.Seconds(), 'f', -1, 64))
	}

	b.WriteString("# HELP agentloop_tick_last_finish_timestamp_seconds Unix time of the most recent tick completion. Use time() - this to alert on stalled loops.\n")
	b.WriteString("# TYPE agentloop_tick_last_finish_timestamp_seconds gauge\n")
	for _, s := range snaps {
		ts := int64(0)
		if !s.LastTickEnd.IsZero() {
			ts = s.LastTickEnd.Unix()
		}
		fmt.Fprintf(&b, "agentloop_tick_last_finish_timestamp_seconds{loop=%s} %d\n", quoteLabel(s.Loop), ts)
	}

	r.renderForge(&b)
	r.renderWebhook(&b)
	r.renderForgeAPI(&b)

	bi := buildinfo.Get()
	b.WriteString("# HELP agentloop_build_info Build metadata of the running agentloop binary.\n")
	b.WriteString("# TYPE agentloop_build_info gauge\n")
	fmt.Fprintf(&b, "agentloop_build_info{version=%s,commit=%s,go_version=%s} 1\n",
		quoteLabel(bi.Version), quoteLabel(bi.CommitShort), quoteLabel(bi.GoVersion))

	_, err := io.WriteString(w, b.String())
	return err
}

// Handler returns an http.Handler that renders the Prometheus exposition.
// The handler sets the canonical text/plain content type with the exposition
// format version so scrapers parse it correctly. A write error to the
// ResponseWriter is intentionally ignored: there is no useful recovery
// action, and the standard pattern is for the client to retry the scrape.
func (r *Registry) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		_ = r.Render(w)
	})
}

// forgeHelp maps each forgemirror metric name to its HELP text.
var forgeHelp = map[string]string{
	forgeReconcileMetric:      "Total Reconciler GETs by result (ok|error).",
	forgeReconcileStuckMetric: "Total times a dirty key crossed a repeated-failure milestone (10, 50, then every 500 attempts) — alert on a non-zero rate (issue #672).",
	forgeDirtyMarkedMetric:    "Total resources marked dirty (webhook + loop-driven hints).",
	forgeResyncMetric:         "Total ResyncLists runs by trigger (startup|periodic).",
}

// forgeAPIHelp maps each forge-API metric name to its HELP text.
var forgeAPIHelp = map[string]string{
	forgeAPICallsMetric:         "Total number of forge HTTP requests by loop, issuing op, repo, method, normalized route and status (issues #512, #620).",
	forgeAPICacheMetric:         "Total number of forge cache lookups by cache name and result (hit|miss).",
	forgeAPIRateLimitMetric:     "Most recent X-RateLimit-Remaining observed on a forge response, per loop/repo/resource.",
	forgeAPIRateLimitMaxMetric:  "Most recent X-RateLimit-Limit observed on a forge response, per loop/repo/resource.",
	forgeAPIRateLimitUsedMetric: "Most recent X-RateLimit-Used observed on a forge response, per loop/repo/resource.",
}

// webhookHelp maps each webhook receiver metric name to its HELP text.
var webhookHelp = map[string]string{
	webhookReceivedMetric: "Total signature-verified forge webhook deliveries by loop and canonical event name. A flat series is a silent delivery outage.",
	webhookRejectedMetric: "Total forge webhook deliveries dropped by the receiver, by reason (disabled|unknown_loop|no_secret|bad_body|too_large|unknown_provider|bad_signature|repo_mismatch).",
}

// renderWebhook writes the webhook-receiver counters, grouped by metric name
// with one HELP/TYPE header each, series sorted alphabetically. Same shape as
// renderForge.
func (r *Registry) renderWebhook(b *strings.Builder) {
	r.mu.Lock()
	series := make([]string, 0, len(r.webhook))
	vals := make(map[string]uint64, len(r.webhook))
	for k, v := range r.webhook {
		series = append(series, k)
		vals[k] = v
	}
	r.mu.Unlock()
	if len(series) == 0 {
		return
	}
	sort.Strings(series)

	emittedHeader := map[string]bool{}
	for _, s := range series {
		name := s
		if i := strings.IndexByte(s, '{'); i >= 0 {
			name = s[:i]
		}
		if !emittedHeader[name] {
			fmt.Fprintf(b, "# HELP %s %s\n", name, webhookHelp[name])
			fmt.Fprintf(b, "# TYPE %s counter\n", name)
			emittedHeader[name] = true
		}
		fmt.Fprintf(b, "%s %d\n", s, vals[s])
	}
}

// renderForge writes the forgemirror counters in stable order: grouped by
// metric name (with one HELP/TYPE header each), series sorted alphabetically.
func (r *Registry) renderForge(b *strings.Builder) {
	r.mu.Lock()
	series := make([]string, 0, len(r.forge))
	vals := make(map[string]uint64, len(r.forge))
	for k, v := range r.forge {
		series = append(series, k)
		vals[k] = v
	}
	r.mu.Unlock()
	if len(series) == 0 {
		return
	}
	sort.Strings(series)

	emittedHeader := map[string]bool{}
	for _, s := range series {
		name := s
		if i := strings.IndexByte(s, '{'); i >= 0 {
			name = s[:i]
		}
		if !emittedHeader[name] {
			fmt.Fprintf(b, "# HELP %s %s\n", name, forgeHelp[name])
			fmt.Fprintf(b, "# TYPE %s counter\n", name)
			emittedHeader[name] = true
		}
		fmt.Fprintf(b, "%s %d\n", s, vals[s])
	}
}

// renderForgeAPI writes the forge HTTP counters, the latency histogram and
// the rate-limit gauges in stable order (counter series, then histogram series,
// then cache-result counter, then gauges). Each metric name emits one
// HELP/TYPE header and its series are sorted alphabetically inside the block
// so a diff against last tick's scrape stays comprehensible.
func (r *Registry) renderForgeAPI(b *strings.Builder) {
	r.mu.Lock()
	counts := copyUint64Map(r.forgeAPI)
	durations := copyUint64Map(r.forgeAPIDuration)
	limits := make(map[string]int64, len(r.forgeAPILimits))
	for k, v := range r.forgeAPILimits {
		limits[k] = v
	}
	r.mu.Unlock()

	renderCounterBlock(b, counts, forgeAPIHelp, []string{forgeAPICallsMetric, forgeAPICacheMetric})

	// Histogram block: bucket/count series are counters, sum is a counter in
	// seconds. The internal _sum_micros storage is converted back to seconds
	// here so the exposed metric matches Prometheus convention.
	hasHistogram := false
	for k := range durations {
		if strings.HasPrefix(k, forgeAPIDurationMetric) {
			hasHistogram = true
			break
		}
	}
	if hasHistogram {
		fmt.Fprintf(b, "# HELP %s Per-call latency distribution of forge HTTP requests, in seconds.\n", forgeAPIDurationMetric)
		fmt.Fprintf(b, "# TYPE %s histogram\n", forgeAPIDurationMetric)
		keys := make([]string, 0, len(durations))
		for k := range durations {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			v := durations[k]
			if strings.Contains(k, "_sum_micros") {
				// Convert to seconds for the exposed _sum series.
				sec := float64(v) / 1e6
				out := strings.Replace(k, "_sum_micros", "_sum", 1)
				fmt.Fprintf(b, "%s %s\n", out, strconv.FormatFloat(sec, 'f', -1, 64))
				continue
			}
			fmt.Fprintf(b, "%s %d\n", k, v)
		}
	}

	if len(limits) > 0 {
		renderGaugeBlock(b, limits, forgeAPIHelp, []string{
			forgeAPIRateLimitMetric,
			forgeAPIRateLimitMaxMetric,
			forgeAPIRateLimitUsedMetric,
		})
	}
}

func copyUint64Map(in map[string]uint64) map[string]uint64 {
	out := make(map[string]uint64, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// renderCounterBlock writes one HELP/TYPE header per metric name in order,
// then all matching series sorted alphabetically. Metrics with no recorded
// series are skipped silently.
func renderCounterBlock(b *strings.Builder, series map[string]uint64, help map[string]string, names []string) {
	for _, name := range names {
		matching := make([]string, 0)
		for k := range series {
			if strings.HasPrefix(k, name+"{") || k == name {
				matching = append(matching, k)
			}
		}
		if len(matching) == 0 {
			continue
		}
		sort.Strings(matching)
		fmt.Fprintf(b, "# HELP %s %s\n", name, help[name])
		fmt.Fprintf(b, "# TYPE %s counter\n", name)
		for _, s := range matching {
			fmt.Fprintf(b, "%s %d\n", s, series[s])
		}
	}
}

// renderGaugeBlock is the gauge analogue of renderCounterBlock.
func renderGaugeBlock(b *strings.Builder, series map[string]int64, help map[string]string, names []string) {
	for _, name := range names {
		matching := make([]string, 0)
		for k := range series {
			if strings.HasPrefix(k, name+"{") || k == name {
				matching = append(matching, k)
			}
		}
		if len(matching) == 0 {
			continue
		}
		sort.Strings(matching)
		fmt.Fprintf(b, "# HELP %s %s\n", name, help[name])
		fmt.Fprintf(b, "# TYPE %s gauge\n", name)
		for _, s := range matching {
			fmt.Fprintf(b, "%s %d\n", s, series[s])
		}
	}
}

// quoteLabel renders a Prometheus label value: enclosed in double quotes with
// backslash, double-quote and newline escaped.
func quoteLabel(v string) string {
	var b strings.Builder
	b.Grow(len(v) + 2)
	b.WriteByte('"')
	for i := 0; i < len(v); i++ {
		switch v[i] {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\n':
			b.WriteString(`\n`)
		default:
			b.WriteByte(v[i])
		}
	}
	b.WriteByte('"')
	return b.String()
}
