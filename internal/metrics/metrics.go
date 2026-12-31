// Package metrics exposes agentloop's counters through the OpenTelemetry metric
// SDK. One MeterProvider per process feeds two readers: a Prometheus exporter
// backed by a process-local *prometheus.Registry that Handler() scrapes, and —
// when OTEL_EXPORTER_OTLP_ENDPOINT (or ..._METRICS_ENDPOINT) is set — a periodic
// OTLP reader that pushes to the same endpoint (the in-cluster OTel collector)
// internal/logging sends logs to. Nothing scrapes agentloop on the cluster's
// behalf; the push is how meters reach VictoriaMetrics.
//
// The registry is process-local: counters accumulate from the first tick after
// start and reset to zero on restart. Consumers handle the reset transparently
// via rate() / increase(); persistence would add complexity for no operational
// gain.
//
// Configuration is the standard OTEL_* environment read by the SDK itself, so
// the resource (service.name=agentloop, service.version, plus whatever
// OTEL_RESOURCE_ATTRIBUTES carries — the deployment sets tenant=agentloop
// there) matches the one internal/tracing builds.
package metrics

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	otelprom "go.opentelemetry.io/otel/exporters/prometheus"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	semconv "go.opentelemetry.io/otel/semconv/v1.27.0"

	"github.com/guettli/agentloop/internal/buildinfo"
	"github.com/guettli/agentloop/internal/forgeapi"
	"github.com/guettli/agentloop/internal/modelusage"
	"github.com/guettli/agentloop/internal/otlpauth"
)

// scopeName namespaces the meter, matching internal/tracing's tracer scope.
const scopeName = "github.com/guettli/agentloop"

// serviceName is the service.name every metric from this process carries. Kept
// in sync with tracing.ServiceName (imported as a literal to avoid a dependency
// cycle-free but pointless package import for one constant).
const serviceName = "agentloop"

// shutdownTimeout bounds the final flush, same reasoning as internal/tracing:
// a tick's metrics are worth a couple of seconds on the way out, never worth
// hanging a rollout on.
const shutdownTimeout = 5 * time.Second

// forgeAPIDurationBuckets is the histogram bucket boundaries (in seconds) for
// per-call forge latency. Picked to span the realistic spread of GitHub REST
// calls — a few ms for a cached 304 up to multi-second large list calls.
var forgeAPIDurationBuckets = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}

// tickDurationBuckets spans a tick: sub-second for an idle poll up to the tens
// of minutes a busy tick with many forge calls can take. The SDK default
// boundaries top out at 10000 *milliseconds worth of unitless numbers*, which
// would put every real tick in one bucket.
var tickDurationBuckets = []float64{0.1, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300, 600, 1800}

// Snapshot is the per-tick delta the loop hands to the registry at the end of
// each Runner.Run. It mirrors the unexported tickStats fields one-for-one so
// the metrics package never depends on internal/loop.
type Snapshot struct {
	Started                   int
	FinishedOK                int
	FinishedFail              int
	Orphans                   int
	Hung                      int
	Quarantined               int
	AutoCleaned               int
	QueuedTransition          int
	CIHeld                    int
	CIPassed                  int
	CIFailed                  int
	CIRelaunched              int
	CIPendingTimedOut         int
	CodePRClosed              int
	NoCodePRTimedOut          int
	SupervisorNotified        int
	IssueUpdated              int
	PRFeedbackRelaunched      int
	CIWorkflowIssuesCreated   int
	CIWorkflowIssuesClosed    int
	CIWorkflowRerunsTriggered int
	CIWorkflowFlakesRecovered int
	RateLimited               int
	AuthHold                  int
	ModelProxyHold            int
	Waiting                   int
	Skipped                   int
	IdleAlerted               int
	StuckAlerted              int
	Merged                    int
	MergeConflictFixes        int
	WaitingForReview          int
	InfraRetried              int
	InfraEscalated            int
	CapacityWaited            int
	TimedOut                  int
	OOMRetried                int
	OOMEscalated              int
	CodePRsReaped             int
	StackRetargeted           int
	ForgeRateLimited          int

	// CodePRsSparedRecovered counts code PRs the orphan reaper left open
	// because their owning ci-failure issue was auto-closed as "CI is green
	// again" — most likely by this very PR's fix (issue #1490).
	CodePRsSparedRecovered int

	// ReviewerHeld counts review runs whose agent could not start at all and
	// that parked the review lane instead of escalating the issue;
	// ReviewerHeldSkipped counts issues start() left queued at the review input
	// label while the lane was parked (issue #1411).
	ReviewerHeld        int
	ReviewerHeldSkipped int

	// ProbeHeld counts runs that failed the repo's capability probe while the
	// loop-wide probe hold was armed (or arming), so they paused the loop
	// instead of spending the issue's infra budget (issue #1481).
	ProbeHeld int

	// AutoMergeUnreviewed counts open, CI-green, opted-in PRs auto-merge
	// declined because no review approval is recorded for the issue (#1411).
	AutoMergeUnreviewed int

	// Inputs maps each prompt's InputLabel to the number of issues that were
	// observed carrying it during the tick.
	Inputs map[string]int

	// IssuesNeedSupervisor is the number of OPEN issues observed carrying
	// SupervisorLabel at the end of the tick. Unlike the counters above it is a
	// gauge (current level, not a delta): it rises when issues escalate and
	// falls back to zero once they are cleared or closed, so an Alertmanager
	// rule can alert on `agentloop_issues_need_supervisor > 0`. See
	// docs/alerting.
	//
	// Open-only is load-bearing: counting closed issues too kept the gauge at a
	// standing level it could never leave (#1474), which makes any threshold
	// alert on it useless.
	IssuesNeedSupervisor int

	// IssuesNeedSupervisorKnown says IssuesNeedSupervisor was actually measured
	// this tick. It is false when the escalation listing failed or the tick
	// ended before it ran; RecordTick then leaves the gauge at its last value
	// instead of publishing a 0 that reads as "every escalation is cleared" —
	// which resolved AgentloopNeedsSupervisor during a forge outage, exactly
	// when the loop could no longer see escalations at all (issue #1478).
	IssuesNeedSupervisorKnown bool

	// ReviewerHold is 1 while the loop's review lane is parked because the
	// reviewing agent cannot start at all, 0 otherwise. Also a gauge, for the
	// same reason: a parked review lane advances no issue and — by design since
	// issue #1411 — escalates none either, so without this the condition moves
	// no counter an operator could alert on. Pair it with the tick's
	// reviewer_held counter, which says how many issues the park touched.
	ReviewerHold int

	// ProbeHold is 1 while the loop is parked because the repo's capability
	// probe failed on consecutive runs (issue #1481). A gauge for ReviewerHold's
	// reason: the park escalates nothing, so this is the only alertable signal.
	ProbeHold int
}

// tickCounts maps each per-tick counter's instrument suffix to its value in s.
// It is the single source of truth for the tick counter set: the keys drive
// instrument creation in NewRegistry and the values drive RecordTick, so adding
// a counter is one line here plus the field on Snapshot.
//
// Each key k becomes the OTel instrument "agentloop.tick.<k>", which the
// Prometheus exporter renders as agentloop_tick_<k>_total{loop="…"}.
func tickCounts(s Snapshot) map[string]int64 {
	return map[string]int64{
		"started":                      int64(s.Started),
		"finished_ok":                  int64(s.FinishedOK),
		"finished_fail":                int64(s.FinishedFail),
		"orphans":                      int64(s.Orphans),
		"hung":                         int64(s.Hung),
		"quarantined":                  int64(s.Quarantined),
		"auto_cleaned":                 int64(s.AutoCleaned),
		"queued_transition":            int64(s.QueuedTransition),
		"ci_held":                      int64(s.CIHeld),
		"ci_passed":                    int64(s.CIPassed),
		"ci_failed":                    int64(s.CIFailed),
		"ci_relaunched":                int64(s.CIRelaunched),
		"ci_pending_timed_out":         int64(s.CIPendingTimedOut),
		"code_pr_closed":               int64(s.CodePRClosed),
		"no_code_pr_timed_out":         int64(s.NoCodePRTimedOut),
		"supervisor_notified":          int64(s.SupervisorNotified),
		"issue_updated":                int64(s.IssueUpdated),
		"pr_feedback":                  int64(s.PRFeedbackRelaunched),
		"ci_workflow_issues_created":   int64(s.CIWorkflowIssuesCreated),
		"ci_workflow_issues_closed":    int64(s.CIWorkflowIssuesClosed),
		"ci_workflow_reruns_triggered": int64(s.CIWorkflowRerunsTriggered),
		"ci_workflow_flakes_recovered": int64(s.CIWorkflowFlakesRecovered),
		"rate_limited":                 int64(s.RateLimited),
		"auth_hold":                    int64(s.AuthHold),
		"model_proxy_hold":             int64(s.ModelProxyHold),
		"waiting":                      int64(s.Waiting),
		"skipped":                      int64(s.Skipped),
		"idle_alerted":                 int64(s.IdleAlerted),
		"stuck_alerted":                int64(s.StuckAlerted),
		"merged":                       int64(s.Merged),
		"merge_conflict_fixes":         int64(s.MergeConflictFixes),
		"waiting_for_review":           int64(s.WaitingForReview),
		"infra_retried":                int64(s.InfraRetried),
		"infra_escalated":              int64(s.InfraEscalated),
		"capacity_waited":              int64(s.CapacityWaited),
		"timed_out":                    int64(s.TimedOut),
		"oom_retried":                  int64(s.OOMRetried),
		"oom_escalated":                int64(s.OOMEscalated),
		"code_prs_reaped":              int64(s.CodePRsReaped),
		"code_prs_spared_recovered":    int64(s.CodePRsSparedRecovered),
		"stack_retargeted":             int64(s.StackRetargeted),
		"forge_rate_limited":           int64(s.ForgeRateLimited),
		"reviewer_held":                int64(s.ReviewerHeld),
		"reviewer_held_skipped":        int64(s.ReviewerHeldSkipped),
		"probe_held":                   int64(s.ProbeHeld),
		"automerge_unreviewed":         int64(s.AutoMergeUnreviewed),
	}
}

// forgeLimitKey identifies one live rate-limit budget. The OTel gauges are
// write-only (a scraper reads them, this process cannot), so the registry keeps
// the last reading here as well for the Web UI's /forge-api budget panel.
type forgeLimitKey struct{ loop, repo, resource string }

// forgeLimitValue is the most recent rate-limit triple for one key.
type forgeLimitValue struct{ remaining, limit, used int64 }

// Registry records agentloop's metrics into an OpenTelemetry MeterProvider and
// serves the Prometheus exposition of them. It is safe for concurrent use.
type Registry struct {
	promReg *prometheus.Registry
	mp      *sdkmetric.MeterProvider

	// Per-tick instruments. tick is keyed by the tickCounts suffix.
	tick         map[string]metric.Int64Counter
	tickInput    metric.Int64Counter
	tickRuns     metric.Int64Counter
	tickErrors   metric.Int64Counter
	tickDuration metric.Float64Histogram
	tickFinish   metric.Int64Gauge

	// issuesNeedSupervisor is the current count of issues carrying
	// SupervisorLabel, recorded every tick (including zero) so an Alertmanager
	// rule can page on `> 0` and recover automatically when it clears.
	issuesNeedSupervisor metric.Int64Gauge

	// reviewerHold is 1 while the loop's review lane is parked because the
	// reviewing agent cannot start (issue #1411), recorded every tick (including
	// zero) so the alert recovers on its own once the reviewer works again.
	reviewerHold metric.Int64Gauge

	// probeHold is 1 while the loop is parked on a failing capability probe
	// (issue #1481), recorded every tick so the alert recovers on its own.
	probeHold metric.Int64Gauge

	// dispatchFailures / lastSuccessfulDispatch make a worker dispatch that
	// fails BEFORE a Pod exists observable. Such a failure (missing RBAC, a
	// retired -secrets Secret, a bad template) escalates no run and moves none
	// of the tick counters — the 2026-09 fleet outage was 100 % dispatch
	// failure yet metrically indistinguishable from a healthy fleet (gitops#353).
	// The gauge is the alerting primitive: it advances ONLY on a real Pod
	// creation, so `time() - it` goes stale on a wedged loop where
	// tick.last_finish (which advances on a failed dispatch too) does not.
	dispatchFailures       metric.Int64Counter
	lastSuccessfulDispatch metric.Int64Gauge

	// runFailures counts agent runs that finished as a failure, labelled by loop
	// and error_kind (infra|timeout|oom|rate_limit|other and the finer ACP kinds
	// finishOne stamps, e.g. queue_dir_preflight_failed). It closes the gap the
	// other failure signals leave for the environment-preflight class: a worker
	// that starts a Pod and then dies on a preflight (the acpx chmod EPERM broke
	// every run in agentloop#1378) escalates to NeedSupervisor but moves no
	// alertable delta — finished_fail lacks the kind, dispatch_failures fires only
	// pre-Pod, and issues.need_supervisor carries no error_kind, so one preflight
	// class failing fleet-wide is indistinguishable from any other backlog of
	// escalations. (Before #1474 that gauge also counted closed issues, so it sat
	// at a standing level nobody could page on at all.) A sustained rate of one
	// preflight kind here is the signal a whole class of runs is failing the same
	// way. (The "other" bucket is broader — it also
	// catches read-error and pre-Pod dispatch cases already counted elsewhere —
	// so alert on the specific *_preflight_failed kinds, not on "other".)
	runFailures metric.Int64Counter

	modelProxyTokens   metric.Int64Counter
	modelProxyRequests metric.Int64Counter

	// Event-sweep instruments. The web UI's SSE poller walks every issue of
	// every loop and was 85% of the daemon's total allocation; none of that was
	// visible as a metric, so it had to be found in a pprof alloc profile and
	// its fix verified the same way (guettli/agentloop#1452).
	//
	// sweepDuration / sweepIssues answer "what does a sweep cost and over how
	// many issues", which is the thing the remaining work on #1452 is trying to
	// reduce. sweepSkipped and sseSubscribers together make the subscriber gate
	// auditable: the gate's whole premise is "nobody is watching, so skip", and
	// the only way to check that premise held in production was to eyeball a
	// goroutine count. A skip ratio near 1 with zero subscribers is the gate
	// working; a skip ratio near 0 means something holds a stream open and the
	// saving is not being realised -- which is exactly the all-or-nothing-on-tab
	// -presence caveat, now measurable instead of argued.
	// sweepAlloc is the one that matters most and was missing from the first
	// cut: every number in #1452 is an ALLOCATION number (85% of total, 2.38
	// GiB/min -> 0.64), and wall-clock duration cannot answer whether the next
	// readIssue fix reduced churn. rate(sweepAlloc)/rate(sweepIssues) is bytes
	// allocated per issue walked, which is precisely the figure the remaining
	// work turns on -- and the only alternative is another pprof fetch, the
	// thing these metrics exist to retire.
	sweepDuration  metric.Float64Histogram
	sweepIssues    metric.Int64Counter
	sweepAlloc     metric.Int64Counter
	sweepSkipped   metric.Int64Counter
	sseSubscribers metric.Int64Gauge

	// forgemirror + webhook instruments, incremented continuously by the
	// Reconciler / mirror / webhook receiver rather than folded in per tick.
	forgeReconcile      metric.Int64Counter
	forgeReconcileStuck metric.Int64Counter
	forgeDirtyMarked    metric.Int64Counter
	forgeResync         metric.Int64Counter
	webhookReceived     metric.Int64Counter
	webhookRejected     metric.Int64Counter
	alertReceived       metric.Int64Counter
	alertRejected       metric.Int64Counter

	// forge HTTP instruments (issue #512), fed by forgeapi.Transport.
	forgeAPIRequests  metric.Int64Counter
	forgeAPICache     metric.Int64Counter
	forgeAPIDuration  metric.Float64Histogram
	forgeAPIRemaining metric.Int64Gauge
	forgeAPILimit     metric.Int64Gauge
	forgeAPIUsed      metric.Int64Gauge

	// forgeAuthFailures counts forge-token auth failures (401s) by loop and
	// status, fed from the loop preflight (issue #973). A flat (zero) series
	// proves the token is healthy; a rising one makes the outage window
	// visible after the fact.
	forgeAuthFailures metric.Int64Counter

	mu sync.Mutex

	// forgeBudgets is the rolling per-minute buckets of forge API calls the
	// Web UI budget dashboard renders as calls/hour + projected exhaustion
	// (issue #632). Buckets older than forgeBudgetWindow are evicted on write.
	forgeBudgets []forgeBudgetBucket

	// forgeLimits is the live rate-limit reading per (loop, repo, resource),
	// the read-side input of ForgeAPIBudgetSnapshot.
	forgeLimits map[forgeLimitKey]forgeLimitValue

	// nowFn is the clock the forge-budget bookkeeping uses. Tests override it so
	// a rolling window is reproducible without wall-clock waits; nil means
	// time.Now.
	nowFn func() time.Time
}

// NewRegistry builds the MeterProvider, installs it as the global one and
// returns a Registry wired to its instruments.
//
// Exporter construction failures are logged and degrade the affected export
// path to nothing: telemetry is never a reason to fail to do the work.
func NewRegistry() *Registry {
	ctx := context.Background()
	promReg := prometheus.NewRegistry()

	opts := []sdkmetric.Option{sdkmetric.WithResource(newResource(ctx))}
	// WithoutScopeInfo keeps otel_scope_* off every series: the scope is always
	// this repo, so it is pure label noise in the exposition.
	promExp, err := otelprom.New(otelprom.WithRegisterer(promReg), otelprom.WithoutScopeInfo())
	if err != nil {
		slog.Warn("metrics: prometheus exporter disabled", "err", err)
	} else {
		opts = append(opts, sdkmetric.WithReader(promExp))
	}
	if os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") != "" || os.Getenv("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT") != "" {
		var expOpts []otlpmetrichttp.Option
		client, err := otlpauth.HTTPClient()
		if err != nil {
			slog.Warn("metrics: OTLP push exporter disabled", "err", err)
		} else {
			if client != nil {
				expOpts = append(expOpts, otlpmetrichttp.WithHTTPClient(client))
			}
			otlpExp, err := otlpmetrichttp.New(ctx, expOpts...)
			if err != nil {
				slog.Warn("metrics: OTLP push exporter disabled", "err", err)
			} else {
				opts = append(opts, sdkmetric.WithReader(sdkmetric.NewPeriodicReader(otlpExp)))
			}
		}
	}

	mp := sdkmetric.NewMeterProvider(opts...)
	otel.SetMeterProvider(mp)
	m := mp.Meter(scopeName)
	registerGoRuntime(m)

	r := &Registry{
		promReg:     promReg,
		mp:          mp,
		tick:        make(map[string]metric.Int64Counter, len(tickCounts(Snapshot{}))),
		forgeLimits: make(map[forgeLimitKey]forgeLimitValue),

		tickInput:    int64Counter(m, "agentloop.tick.input", "Issues observed carrying a prompt's InputLabel."),
		tickRuns:     int64Counter(m, "agentloop.tick.runs", "Ticks the loop has completed."),
		tickErrors:   int64Counter(m, "agentloop.tick.errors", "Ticks that returned a non-nil error."),
		tickDuration: secondsHistogram(m, "agentloop.tick.duration", "Wall-clock duration of a tick.", tickDurationBuckets),
		tickFinish:   int64Gauge(m, "agentloop.tick.last_finish_timestamp", "Unix time of the most recent tick completion. Alert on time() - this.", "s"),

		sweepDuration: secondsHistogram(m, "agentloop.webui.sweep.duration",
			"Wall-clock duration of one web-UI event sweep over a loop's issues. Labelled by sweep (dashboard|issues).", tickDurationBuckets),
		sweepIssues: int64Counter(m, "agentloop.webui.sweep.issues",
			"Issues walked by web-UI event sweeps. Divide by the sweep.duration count for the SAME sweep label to get issues-per-sweep; against an unfiltered count it reads half, because the dashboard sweep has a duration and no issues."),
		sweepAlloc: int64Counter(m, "agentloop.webui.sweep.allocated_bytes",
			"Bytes allocated by the Go heap during web-UI event sweeps. Divide by sweep.issues for bytes-per-issue-walked."),
		sweepSkipped: int64Counter(m, "agentloop.webui.sweep.skipped",
			"Event sweeps skipped because no SSE subscriber was connected. Compare with sweep.duration count: a high ratio is the subscriber gate paying off."),
		sseSubscribers: int64Gauge(m, "agentloop.webui.sse.subscribers",
			"Currently connected SSE subscribers. The subscriber gate skips the sweep at zero, so this is what says whether the gate can engage at all.", ""),

		issuesNeedSupervisor: int64Gauge(m, "agentloop.issues.need_supervisor", "Open issues currently carrying SupervisorLabel. Alert on > 0 (see docs/alerting).", ""),
		reviewerHold:         int64Gauge(m, "agentloop.reviewer_hold", "1 while the loop's review lane is parked because the reviewing agent cannot start at all. A parked lane escalates nothing by design, so this gauge is the only signal. Alert on > 0 (see docs/alerting).", ""),
		probeHold:            int64Gauge(m, "agentloop.probe_hold", "1 while the loop is parked because the repo's capability probe (preflightCommands) failed on consecutive runs. A parked loop escalates nothing by design, so this gauge is the only signal. Alert on > 0 (see docs/alerting).", ""),

		dispatchFailures:       int64Counter(m, "agentloop.dispatch_failures", "Worker dispatches that failed before a Pod was created, by loop and reason (rbac_forbidden|legacy_secret|template|other). A pre-Pod failure moves no other counter, so a non-zero rate here is the only signal a loop cannot start workers at all."),
		lastSuccessfulDispatch: int64Gauge(m, "agentloop.last_successful_dispatch_timestamp", "Unix time a worker was last successfully dispatched (Job created) for a loop. Advances only on a real dispatch (unlike tick.last_finish); alert on time() - this while the loop has open input.", "s"),

		runFailures: int64Counter(m, "agentloop.run_failures", "Agent runs that finished as a failure, by loop and error_kind. Unlike dispatch_failures (pre-Pod only) or finished_fail (no kind) this carries the classification, so an alert can fire on a sustained rate of one infra-class kind (queue_dir_preflight_failed|infra|oom|timeout) that breaks every run."),

		modelProxyTokens: int64Counter(m, "agentloop.model_proxy.tokens",
			"Tokens the provider reported in Messages responses forwarded by the model proxy, by loop, model and kind (input|output|cache_read|cache_creation). Measured by the daemon, not reported by the worker (#1585 step 4)."),
		modelProxyRequests: int64Counter(m, "agentloop.model_proxy.requests",
			"Successful Messages responses forwarded by the model proxy, by loop, model and complete (false: the response broke off before its final usage, so output tokens may be undercounted)."),

		forgeReconcile:      int64Counter(m, "forgemirror.reconcile", "Reconciler GETs by result (ok|error)."),
		forgeReconcileStuck: int64Counter(m, "forgemirror.reconcile_stuck", "Dirty keys crossing a repeated-failure milestone (issue #672)."),
		forgeDirtyMarked:    int64Counter(m, "forgemirror.dirty_marked", "Resources marked dirty (webhook + loop-driven hints)."),
		forgeResync:         int64Counter(m, "forgemirror.resync", "ResyncLists runs by trigger (startup|periodic)."),
		webhookReceived:     int64Counter(m, "agentloop.webhook.received", "Signature-verified forge webhook deliveries. A flat series is a silent delivery outage."),
		webhookRejected:     int64Counter(m, "agentloop.webhook.rejected", "Forge webhook deliveries dropped by the receiver, by reason."),
		alertReceived:       int64Counter(m, "agentloop.alert.received", "Authenticated Alertmanager alert deliveries accepted by the SRE receiver, by loop and status."),
		alertRejected:       int64Counter(m, "agentloop.alert.rejected", "Alertmanager alert deliveries dropped by the SRE receiver, by reason."),

		forgeAPIRequests:  int64Counter(m, "agentloop.forge_api.requests", "Forge HTTP requests by loop, op, repo, method, route and status (issues #512, #620)."),
		forgeAPICache:     int64Counter(m, "agentloop.forge_api.cache", "Forge cache lookups by cache name and result (hit|miss)."),
		forgeAPIDuration:  secondsHistogram(m, "agentloop.forge_api.duration", "Per-call latency of forge HTTP requests.", forgeAPIDurationBuckets),
		forgeAPIRemaining: int64Gauge(m, "agentloop.forge_api.ratelimit_remaining", "Most recent X-RateLimit-Remaining per loop/repo/resource.", ""),
		forgeAPILimit:     int64Gauge(m, "agentloop.forge_api.ratelimit_limit", "Most recent X-RateLimit-Limit per loop/repo/resource.", ""),
		forgeAPIUsed:      int64Gauge(m, "agentloop.forge_api.ratelimit_used", "Most recent X-RateLimit-Used per loop/repo/resource.", ""),

		forgeAuthFailures: int64Counter(m, "agentloop.forge_auth.failures", "Forge-token auth failures (401) by loop and status. A flat series proves the token is healthy (issue #973)."),
	}
	for name := range tickCounts(Snapshot{}) {
		r.tick[name] = int64Counter(m, "agentloop.tick."+name, "")
	}

	// build_info: a constant 1 carrying the running binary's version metadata,
	// so a scrape identifies which build produced the numbers beside it.
	bi := buildinfo.Get()
	int64Gauge(m, "agentloop.build_info", "Build metadata of the running agentloop binary.", "").
		Record(ctx, 1,
			metric.WithAttributes(
				attribute.String("version", bi.Version),
				attribute.String("commit", bi.CommitShort),
				attribute.String("go_version", bi.GoVersion),
			))

	return r
}

// newResource mirrors internal/tracing's resource so metrics and spans from the
// same process land under the same service.name / tenant.
func newResource(ctx context.Context) *resource.Resource {
	res, err := resource.New(ctx,
		resource.WithFromEnv(),
		resource.WithTelemetrySDK(),
		resource.WithAttributes(
			semconv.ServiceName(serviceName),
			semconv.ServiceVersion(buildinfo.Get().Version),
			attribute.String("agentloop.pod", os.Getenv("POD_NAME")),
		),
	)
	if err != nil {
		slog.Warn("metrics: build resource", "err", err)
		return resource.Default()
	}
	return res
}

// int64Counter / int64Gauge / secondsHistogram construct instruments, logging
// (rather than propagating) the only error the SDK returns here — an invalid
// instrument name, which is a programming bug, not a runtime condition. The
// returned instrument is usable either way.
func int64Counter(m metric.Meter, name, help string) metric.Int64Counter {
	c, err := m.Int64Counter(name, metric.WithDescription(help))
	logInstrumentErr(name, err)
	return c
}

func int64Gauge(m metric.Meter, name, help, unit string) metric.Int64Gauge {
	g, err := m.Int64Gauge(name, metric.WithDescription(help), metric.WithUnit(unit))
	logInstrumentErr(name, err)
	return g
}

func secondsHistogram(m metric.Meter, name, help string, buckets []float64) metric.Float64Histogram {
	opts := []metric.Float64HistogramOption{metric.WithDescription(help), metric.WithUnit("s")}
	if len(buckets) > 0 {
		opts = append(opts, metric.WithExplicitBucketBoundaries(buckets...))
	}
	h, err := m.Float64Histogram(name, opts...)
	logInstrumentErr(name, err)
	return h
}

func logInstrumentErr(name string, err error) {
	if err != nil {
		slog.Warn("metrics: instrument creation failed", "instrument", name, "err", err)
	}
}

// Shutdown flushes and stops the MeterProvider. The owner of the registry
// defers it; there is deliberately no process-global list of registries to
// flush, because the owner already has a scope to defer in.
//
// The caller passes a context detached from the one cancelled by SIGTERM: the
// OTLP exporter has a batch worth keeping at exactly the moment that context
// is cancelled, and exporting under a cancelled context drops it.
func (r *Registry) Shutdown(ctx context.Context) error {
	if r == nil || r.mp == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, shutdownTimeout)
	defer cancel()
	return r.mp.Shutdown(ctx)
}

// Handler returns an http.Handler serving the Prometheus exposition of this
// registry's meter provider.
func (r *Registry) Handler() http.Handler {
	return promhttp.HandlerFor(r.promReg, promhttp.HandlerOpts{})
}

// SetClock overrides the registry's clock. Only forge-budget bookkeeping and the
// ForgeAPIBudgetSnapshot read path consult it; instrument writes stay
// clock-independent. Passing nil restores time.Now.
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

// ---- forgemirror counters --------------------------------------------------

// IncForgeReconcile counts one Reconciler GET outcome ("ok" | "error") for loop.
func (r *Registry) IncForgeReconcile(loop, result string) {
	if r == nil {
		return
	}
	r.forgeReconcile.Add(context.Background(), 1, metric.WithAttributes(
		attribute.String("loop", loop), attribute.String("result", result)))
}

// IncForgeReconcileStuck counts one reconcile key crossing a repeated-failure
// milestone for loop (see forgemirror.stuckReconcileMilestone). A non-zero rate
// on this series is the alert that a dirty key is wedged rather than transiently
// failing.
func (r *Registry) IncForgeReconcileStuck(loop string) {
	if r == nil {
		return
	}
	r.forgeReconcileStuck.Add(context.Background(), 1, metric.WithAttributes(attribute.String("loop", loop)))
}

// IncForgeDirtyMarked counts one resource marked dirty for loop.
func (r *Registry) IncForgeDirtyMarked(loop string) {
	if r == nil {
		return
	}
	r.forgeDirtyMarked.Add(context.Background(), 1, metric.WithAttributes(attribute.String("loop", loop)))
}

// IncForgeResync counts one ResyncLists run by trigger ("startup" | "periodic")
// for loop.
func (r *Registry) IncForgeResync(loop, trigger string) {
	if r == nil {
		return
	}
	r.forgeResync.Add(context.Background(), 1, metric.WithAttributes(
		attribute.String("loop", loop), attribute.String("trigger", trigger)))
}

// ---- webhook receiver counters ---------------------------------------------

// IncWebhookReceived counts one signature-verified forge webhook delivery for
// loop, labelled by canonical event name (issues, issue_comment, pull_request,
// check_suite, status, ping, …).
func (r *Registry) IncWebhookReceived(loop, event string) {
	if r == nil {
		return
	}
	r.webhookReceived.Add(context.Background(), 1, metric.WithAttributes(
		attribute.String("loop", loop), attribute.String("event", event)))
}

// IncWebhookRejected counts one webhook delivery the receiver dropped, labelled
// by reason (disabled, unknown_loop, no_secret, bad_body, too_large,
// unknown_provider, bad_signature, repo_mismatch). A non-zero rate flags a
// misconfigured hook, a secret mismatch, or a spoofed caller.
func (r *Registry) IncWebhookRejected(reason string) {
	if r == nil {
		return
	}
	r.webhookRejected.Add(context.Background(), 1, metric.WithAttributes(attribute.String("reason", reason)))
}

// IncAlertReceived counts one authenticated Alertmanager delivery the SRE
// receiver accepted for loop, labelled by status (firing, resolved).
func (r *Registry) IncAlertReceived(loop, status string) {
	if r == nil {
		return
	}
	r.alertReceived.Add(context.Background(), 1, metric.WithAttributes(
		attribute.String("loop", loop), attribute.String("status", status)))
}

// IncAlertRejected counts one Alertmanager delivery the SRE receiver dropped,
// labelled by reason (disabled, unknown_loop, not_enabled, no_secret,
// bad_token, bad_body, too_large, bad_payload, ingest_error). A non-zero rate
// flags a misconfigured Alertmanager webhook, a token mismatch, or a spoofed
// caller.
func (r *Registry) IncAlertRejected(reason string) {
	if r == nil {
		return
	}
	r.alertRejected.Add(context.Background(), 1, metric.WithAttributes(attribute.String("reason", reason)))
}

// ---- dispatch health (issue #1331) -----------------------------------------

// IncDispatchFailure counts one worker dispatch that failed before a Pod was
// created for loop, by coarse reason (rbac_forbidden | legacy_secret | template
// | other). It is the counterpart of RecordDispatchSuccess: together they make
// a pre-Pod dispatch failure — which escalates no run and moves no tick counter
// — visible. See gitops#353.
func (r *Registry) IncDispatchFailure(loop, reason string) {
	if r == nil {
		return
	}
	r.dispatchFailures.Add(context.Background(), 1, metric.WithAttributes(
		attribute.String("loop", loop), attribute.String("reason", reason)))
}

// IncRunFailure counts one agent run that finished as a failure for loop,
// labelled by errorKind (the same classification finishOne stamps on the run's
// span and "run outcome" log). The kind is sanitized (see sanitizeErrorKind)
// before it becomes a label, so a misbehaving ACP adapter cannot explode series
// cardinality on the shared TSDB. This is the delta the alerting rule watches
// for a whole class of runs failing the same way (see docs/alerting).
func (r *Registry) IncRunFailure(loop, errorKind string) {
	if r == nil {
		return
	}
	r.runFailures.Add(context.Background(), 1, metric.WithAttributes(
		attribute.String("loop", loop), attribute.String("error_kind", sanitizeErrorKind(errorKind))))
}

// RecordModelUsage counts one Messages response the model proxy forwarded for
// loop and the tokens it used. The model becomes a label after
// sanitizeModel, so a provider cannot mint unbounded series.
func (r *Registry) RecordModelUsage(loop string, u modelusage.Usage) {
	if r == nil {
		return
	}
	ctx := context.Background()
	model := sanitizeModel(u.Model)
	r.modelProxyRequests.Add(ctx, 1, metric.WithAttributes(attribute.String("loop", loop),
		attribute.String("model", model), attribute.Bool("complete", !u.Incomplete)))
	for _, k := range []struct {
		kind string
		n    int64
	}{
		{"input", u.InputTokens},
		{"output", u.OutputTokens},
		{"cache_read", u.CacheReadInputTokens},
		{"cache_creation", u.CacheCreationInputTokens},
	} {
		if k.n <= 0 {
			continue
		}
		r.modelProxyTokens.Add(ctx, k.n, metric.WithAttributes(attribute.String("loop", loop),
			attribute.String("model", model), attribute.String("kind", k.kind)))
	}
}

// sanitizeModel bounds the model label. The model id is the one the
// response names, which the worker chose in its request; on OpenRouter that
// can be any of hundreds of models and variants. Only Claude models keep
// their id (claude-opus-4-5-20251101, anthropic/claude-opus-4.5), and only
// when it is short and slug-shaped; everything else is "other". The run's
// ledger keeps the exact id.
func sanitizeModel(model string) string {
	if len(model) > 80 || (!strings.HasPrefix(model, "claude-") && !strings.HasPrefix(model, "anthropic/claude-")) {
		return "other"
	}
	for _, c := range model {
		if !isSlugChar(c) && c != '.' && c != '/' {
			return "other"
		}
	}
	return model
}

// sanitizeErrorKind bounds the cardinality of the run_failures error_kind label.
// On the generic failure path that value is acpx's error.data.errorKind, passed
// through verbatim (internal/agent/result.go), so the set is only as bounded as
// an external binary keeps it. A well-behaved kind is a short lowercase slug
// (infra, timeout, queue_dir_preflight_failed, …); anything else — free text, an
// embedded id or path, an overlong string, upper-case — is collapsed to "other"
// so a single misbehaving adapter can never mint unbounded time series. A
// slug-shaped kind passes through unchanged, so a future *_preflight_failed kind
// still reaches the alert with no code change. Empty (a success reached this by
// mistake, or an unclassified failure) also becomes "other".
func sanitizeErrorKind(kind string) string {
	if kind == "" || len(kind) > 40 {
		return "other"
	}
	for _, c := range kind {
		if !isSlugChar(c) {
			return "other"
		}
	}
	return kind
}

// isSlugChar reports whether c may appear in a sanitized error_kind slug:
// lowercase ASCII letters, digits, underscore or hyphen.
func isSlugChar(c rune) bool {
	return (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '-'
}

// RecordDispatchSuccess stamps loop's most recent successful worker-Pod
// creation with the current time. It advances only here, so a loop whose
// dispatches all fail leaves this gauge stale even though tick.last_finish
// keeps refreshing — the property that lets `time() - this` alert on a wedged
// loop.
func (r *Registry) RecordDispatchSuccess(loop string) {
	if r == nil {
		return
	}
	r.lastSuccessfulDispatch.Record(context.Background(), r.now().Unix(),
		metric.WithAttributes(attribute.String("loop", loop)))
}

// ---- forge API instrumentation (issue #512) --------------------------------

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
	ctx := context.Background()
	r.forgeAPIRequests.Add(ctx, 1, metric.WithAttributes(
		attribute.String("loop", c.Loop),
		attribute.String("op", c.Op),
		attribute.String("repo", c.Repo),
		attribute.String("method", c.Method),
		attribute.String("route", c.Route),
		attribute.String("status", status),
	))
	r.forgeAPIDuration.Record(ctx, c.Duration.Seconds(), metric.WithAttributes(
		attribute.String("loop", c.Loop),
		attribute.String("repo", c.Repo),
		attribute.String("method", c.Method),
		attribute.String("route", c.Route),
	))

	r.mu.Lock()
	r.recordForgeBudgetCall(c, r.now())
	r.mu.Unlock()
}

// RecordRateLimit implements forgeapi.Observer.
func (r *Registry) RecordRateLimit(e forgeapi.RateLimitEvent) {
	if r == nil || !e.HasBudget() {
		return
	}
	ctx := context.Background()
	attrs := metric.WithAttributes(
		attribute.String("loop", e.Loop),
		attribute.String("repo", e.Repo),
		attribute.String("resource", e.Resource),
	)
	r.forgeAPIRemaining.Record(ctx, e.Remaining, attrs)
	r.forgeAPILimit.Record(ctx, e.Limit, attrs)
	r.forgeAPIUsed.Record(ctx, e.Used, attrs)

	// The gauges are write-only from here; keep the last reading for the Web
	// UI's budget projection (see ForgeAPIBudgetSnapshot).
	r.mu.Lock()
	r.forgeLimits[forgeLimitKey{loop: e.Loop, repo: e.Repo, resource: e.Resource}] = forgeLimitValue{
		remaining: e.Remaining, limit: e.Limit, used: e.Used,
	}
	r.mu.Unlock()
}

// IncForgeAuthFailure counts one forge-token auth failure for loop, labelled
// by HTTP status (e.g. "401"). Rendered as
// agentloop_forge_auth_failures_total{loop,status} (issue #973).
func (r *Registry) IncForgeAuthFailure(loop, status string) {
	if r == nil {
		return
	}
	r.forgeAuthFailures.Add(context.Background(), 1, metric.WithAttributes(
		attribute.String("loop", loop), attribute.String("status", status)))
}

// RecordCache implements forgeapi.Observer.
func (r *Registry) RecordCache(cache, result string) {
	if r == nil {
		return
	}
	r.forgeAPICache.Add(context.Background(), 1, metric.WithAttributes(
		attribute.String("cache", cache), attribute.String("result", result)))
}

// ---- per-tick counters -----------------------------------------------------

// RecordTick adds one tick's deltas to the cumulative counters for loopName.
// finishedAt is the wall-clock time the tick completed; duration is its elapsed
// time; runErr is the error returned by Runner.Run (nil means the tick
// succeeded).
func (r *Registry) RecordTick(loopName string, snap Snapshot, duration time.Duration, finishedAt time.Time, runErr error) {
	if r == nil {
		return
	}
	ctx := context.Background()
	loop := metric.WithAttributes(attribute.String("loop", loopName))

	for name, v := range tickCounts(snap) {
		if v > 0 {
			r.tick[name].Add(ctx, v, loop)
		}
	}
	for label, v := range snap.Inputs {
		if v > 0 {
			r.tickInput.Add(ctx, int64(v), metric.WithAttributes(
				attribute.String("loop", loopName), attribute.String("label", label)))
		}
	}
	r.tickRuns.Add(ctx, 1, loop)
	if runErr != nil {
		r.tickErrors.Add(ctx, 1, loop)
	}
	r.tickDuration.Record(ctx, duration.Seconds(), loop)
	if !finishedAt.IsZero() {
		r.tickFinish.Record(ctx, finishedAt.Unix(), loop)
	}
	// Recorded on every tick that measured it, including zero, so the gauge
	// falls back to 0 the tick after the last escalation clears rather than
	// sticking at its peak. A tick that could not measure it records nothing,
	// so the series keeps its last real value (see IssuesNeedSupervisorKnown);
	// the failed tick still counts on tick_errors.
	if snap.IssuesNeedSupervisorKnown {
		r.issuesNeedSupervisor.Record(ctx, int64(snap.IssuesNeedSupervisor), loop)
	}
	r.reviewerHold.Record(ctx, int64(snap.ReviewerHold), loop)
	r.probeHold.Record(ctx, int64(snap.ProbeHold), loop)
}

// RecordSweep records one completed web-UI event sweep: which sweep it was
// ("dashboard" or "issues"), how long it took, how many issues it walked and
// how many bytes it allocated.
//
// Exists because the sweep was 85% of the daemon's allocation and entirely
// invisible: it had to be found in a pprof alloc profile and its fix verified
// the same way. Nil-tolerant so webui can call it unconditionally.
//
// issues is 0 for the dashboard sweep, whose issue walk happens inside the
// Data helpers; a 0 is skipped rather than added, so sweep.issues stays a
// count of issues actually walked instead of being diluted by the dashboard
// sweep's zeroes.
func (r *Registry) RecordSweep(sweep string, d time.Duration, issues int, allocBytes uint64) {
	if r == nil {
		return
	}
	ctx := context.Background()
	attrs := metric.WithAttributes(attribute.String("sweep", sweep))
	r.sweepDuration.Record(ctx, d.Seconds(), attrs)
	if issues > 0 {
		r.sweepIssues.Add(ctx, int64(issues), attrs)
	}
	// Guard the conversion: the delta is process-wide, so an int64 overflow
	// would need an absurd value, but a counter must never go backwards.
	if allocBytes > 0 && allocBytes <= 1<<62 {
		r.sweepAlloc.Add(ctx, int64(allocBytes), attrs)
	}
}

// RecordSweepSkipped records one sweep skipped for want of a subscriber. With
// RecordSubscribers it makes the gate auditable: the premise is "nobody is
// watching", and before this the only way to check it in production was to
// eyeball a goroutine count.
//
// Takes no subscriber count on purpose -- it is only ever called inside a
// "subscribers == 0" branch, so a parameter here would be a compile-time
// constant 0. The count comes from RecordSubscribers, which the caller invokes
// on BOTH branches.
func (r *Registry) RecordSweepSkipped() {
	if r == nil {
		return
	}
	r.sweepSkipped.Add(context.Background(), 1)
}

// RecordSubscribers records the live SSE subscriber count. Called on every
// sweep, skipped or not, so the gauge reflects reality in both branches rather
// than only ever going to zero.
func (r *Registry) RecordSubscribers(n int) {
	if r == nil {
		return
	}
	r.sseSubscribers.Record(context.Background(), int64(n))
}
