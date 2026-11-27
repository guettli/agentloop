package metrics

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/modelusage"
)

// scrape renders the registry's Prometheus exposition through Handler, which is
// the only output path the process has — the tests assert on what a scraper
// would actually see.
func scrape(t *testing.T, r *Registry) string {
	t.Helper()
	rec := httptest.NewRecorder()
	r.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != 200 {
		t.Fatalf("/metrics: status %d", rec.Code)
	}
	return rec.Body.String()
}

// mustContain fails with the whole exposition attached — a missing series is
// almost always a label-shape surprise, and seeing the neighbours explains it.
func mustContain(t *testing.T, out string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(out, w) {
			t.Errorf("exposition missing %q\n--- output ---\n%s", w, out)
		}
	}
}

func TestTickCountsMapsEveryField(t *testing.T) {
	// Distinct values so a field accidentally wired to another field's key is
	// caught rather than silently passing.
	snap := Snapshot{
		Started:                   1,
		FinishedOK:                2,
		FinishedFail:              3,
		Orphans:                   4,
		Hung:                      5,
		Quarantined:               6,
		AutoCleaned:               7,
		QueuedTransition:          41,
		CIHeld:                    8,
		CIPassed:                  9,
		CIFailed:                  10,
		CIRelaunched:              11,
		CIPendingTimedOut:         12,
		SupervisorNotified:        13,
		IssueUpdated:              14,
		PRFeedbackRelaunched:      15,
		CIWorkflowIssuesCreated:   16,
		CIWorkflowIssuesClosed:    37,
		RateLimited:               17,
		Waiting:                   18,
		Skipped:                   19,
		IdleAlerted:               20,
		Merged:                    21,
		MergeConflictFixes:        22,
		WaitingForReview:          23,
		InfraRetried:              24,
		InfraEscalated:            25,
		CapacityWaited:            38,
		TimedOut:                  26,
		OOMRetried:                39,
		OOMEscalated:              40,
		StackRetargeted:           28,
		ForgeRateLimited:          29,
		CodePRsReaped:             30,
		CodePRsSparedRecovered:    45,
		StuckAlerted:              31,
		CodePRClosed:              32,
		AuthHold:                  33,
		CIWorkflowRerunsTriggered: 34,
		CIWorkflowFlakesRecovered: 35,
		NoCodePRTimedOut:          36,
		ReviewerHeld:              42,
		ReviewerHeldSkipped:       43,
		AutoMergeUnreviewed:       44,
		ProbeHeld:                 46,
		ModelProxyHold:            47,
	}
	want := map[string]int64{
		"started":                      1,
		"finished_ok":                  2,
		"finished_fail":                3,
		"orphans":                      4,
		"hung":                         5,
		"quarantined":                  6,
		"auto_cleaned":                 7,
		"queued_transition":            41,
		"ci_held":                      8,
		"ci_passed":                    9,
		"ci_failed":                    10,
		"ci_relaunched":                11,
		"ci_pending_timed_out":         12,
		"supervisor_notified":          13,
		"issue_updated":                14,
		"pr_feedback":                  15,
		"ci_workflow_issues_created":   16,
		"ci_workflow_issues_closed":    37,
		"rate_limited":                 17,
		"waiting":                      18,
		"skipped":                      19,
		"idle_alerted":                 20,
		"merged":                       21,
		"merge_conflict_fixes":         22,
		"waiting_for_review":           23,
		"infra_retried":                24,
		"infra_escalated":              25,
		"timed_out":                    26,
		"stack_retargeted":             28,
		"forge_rate_limited":           29,
		"code_prs_reaped":              30,
		"code_prs_spared_recovered":    45,
		"stuck_alerted":                31,
		"code_pr_closed":               32,
		"auth_hold":                    33,
		"ci_workflow_reruns_triggered": 34,
		"ci_workflow_flakes_recovered": 35,
		"no_code_pr_timed_out":         36,
		"capacity_waited":              38,
		"oom_retried":                  39,
		"oom_escalated":                40,
		"reviewer_held":                42,
		"reviewer_held_skipped":        43,
		"automerge_unreviewed":         44,
		"probe_held":                   46,
		"model_proxy_hold":             47,
	}
	if got := tickCounts(snap); !reflect.DeepEqual(got, want) {
		t.Fatalf("tickCounts mismatch\ngot:  %v\nwant: %v", got, want)
	}

	// Every key must reach the exposition as its own counter series.
	r := NewRegistry()
	r.RecordTick("alpha", snap, 500*time.Millisecond, time.Unix(1700000000, 0), nil)
	out := scrape(t, r)
	for name, v := range want {
		mustContain(t, out, fmt.Sprintf("agentloop_tick_%s_total{loop=\"alpha\"} %d", name, v))
	}
}

func TestRecordTickAccumulates(t *testing.T) {
	r := NewRegistry()
	t0 := time.Unix(1700000000, 0)
	r.RecordTick("alpha", Snapshot{Started: 2, FinishedOK: 1, Inputs: map[string]int{"loop/plan": 1}},
		100*time.Millisecond, t0, nil)
	r.RecordTick("alpha", Snapshot{Started: 3, FinishedFail: 1, Inputs: map[string]int{"loop/plan": 2}},
		200*time.Millisecond, t0.Add(time.Minute), errors.New("boom"))
	r.RecordTick("bravo", Snapshot{Started: 1}, 300*time.Millisecond, t0, nil)

	mustContain(t, scrape(t, r),
		`agentloop_tick_started_total{loop="alpha"} 5`,
		`agentloop_tick_started_total{loop="bravo"} 1`,
		`agentloop_tick_finished_ok_total{loop="alpha"} 1`,
		`agentloop_tick_finished_fail_total{loop="alpha"} 1`,
		`agentloop_tick_input_total{label="loop/plan",loop="alpha"} 3`,
		`agentloop_tick_runs_total{loop="alpha"} 2`,
		`agentloop_tick_errors_total{loop="alpha"} 1`,
		`# TYPE agentloop_tick_duration_seconds histogram`,
		`agentloop_tick_duration_seconds_count{loop="alpha"} 2`,
		`agentloop_tick_last_finish_timestamp_seconds{loop="alpha"} 1.70000006e+09`,
	)
}

// The supervisor escalation gauge tracks the current level: it reflects the
// latest tick's count (not an accumulation) so Alertmanager can page on `> 0`
// and recover once a human clears the last escalation.
func TestRecordTickIssuesNeedSupervisorGauge(t *testing.T) {
	r := NewRegistry()
	t0 := time.Unix(1700000000, 0)

	r.RecordTick("alpha", Snapshot{IssuesNeedSupervisor: 2, IssuesNeedSupervisorKnown: true}, time.Second, t0, nil)
	mustContain(t, scrape(t, r), `agentloop_issues_need_supervisor{loop="alpha"} 2`)

	// A later tick with the escalation cleared drops the gauge back to zero
	// rather than leaving it stuck at the peak.
	r.RecordTick("alpha", Snapshot{IssuesNeedSupervisor: 0, IssuesNeedSupervisorKnown: true}, time.Second, t0.Add(time.Minute), nil)
	mustContain(t, scrape(t, r), `agentloop_issues_need_supervisor{loop="alpha"} 0`)
}

// A tick that could not list escalations (forge outage, expired token) must
// not publish 0: that resolved the alert exactly when escalations became
// invisible (issue #1478). The gauge keeps its last measured value.
func TestRecordTickIssuesNeedSupervisorUnknownKeepsLastValue(t *testing.T) {
	r := NewRegistry()
	t0 := time.Unix(1700000000, 0)

	r.RecordTick("alpha", Snapshot{IssuesNeedSupervisor: 3, IssuesNeedSupervisorKnown: true}, time.Second, t0, nil)
	r.RecordTick("alpha", Snapshot{}, time.Second, t0.Add(time.Minute), errors.New("list NeedSupervisor: 401"))
	mustContain(t, scrape(t, r), `agentloop_issues_need_supervisor{loop="alpha"} 3`)
}

func TestHandlerServesPrometheusTextWithBuildInfo(t *testing.T) {
	r := NewRegistry()
	r.RecordTick("alpha", Snapshot{Started: 1}, time.Second, time.Unix(1700000000, 0), nil)

	rec := httptest.NewRecorder()
	r.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != 200 {
		t.Fatalf("status: want 200, got %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") || !strings.Contains(ct, "version=0.0.4") {
		t.Errorf("Content-Type: got %q", ct)
	}
	mustContain(t, rec.Body.String(),
		`agentloop_tick_started_total{loop="alpha"} 1`,
		`# TYPE agentloop_build_info gauge`,
		`agentloop_build_info{`,
		// The OTel resource lands on target_info; it is what ties a scrape to
		// the same service.name the traces carry.
		`target_info{`,
		`service_name="agentloop"`,
	)
}

func TestRegistryNilSafe(t *testing.T) {
	var r *Registry
	// The forgemirror adapter and the webhook receiver both wrap a
	// possibly-nil registry; none of these may panic.
	r.IncForgeReconcile("agentloop", "ok")
	r.IncForgeReconcileStuck("agentloop")
	r.IncForgeDirtyMarked("agentloop")
	r.IncForgeResync("agentloop", "startup")
	r.IncWebhookReceived("agentloop", "issues")
	r.IncWebhookRejected("bad_signature")
	r.RecordCache("c", "hit")
	r.RecordTick("agentloop", Snapshot{Started: 1}, time.Second, time.Now(), nil)
	r.SetClock(time.Now)
	r.RecordModelUsage("agentloop", modelusage.Usage{InputTokens: 1})
}

func TestDispatchHealthMetrics(t *testing.T) {
	r := NewRegistry()

	// A failed dispatch: one counter increment, labelled by loop+reason.
	r.IncDispatchFailure("alpha", "rbac_forbidden")
	r.IncDispatchFailure("alpha", "rbac_forbidden")
	r.IncDispatchFailure("alpha", "legacy_secret")

	// A successful dispatch stamps the gauge with the (overridden) clock.
	r.SetClock(func() time.Time { return time.Unix(1700000000, 0) })
	r.RecordDispatchSuccess("alpha")

	mustContain(t, scrape(t, r),
		`agentloop_dispatch_failures_total{loop="alpha",reason="rbac_forbidden"} 2`,
		`agentloop_dispatch_failures_total{loop="alpha",reason="legacy_secret"} 1`,
		`agentloop_last_successful_dispatch_timestamp_seconds{loop="alpha"} 1.7e+09`,
	)
}

func TestDispatchHealthNilSafe(t *testing.T) {
	var r *Registry
	// The loop guards with `if r.Metrics != nil`, but the methods must also be
	// nil-safe like every other recorder here.
	r.IncDispatchFailure("alpha", "other")
	r.RecordDispatchSuccess("alpha")
}

func TestRunFailuresExposed(t *testing.T) {
	r := NewRegistry()
	// The failure that motivated this counter: a worker-side preflight EPERM that
	// dies every run. Two of the same kind on one loop must sum on one series.
	r.IncRunFailure("parca", "queue_dir_preflight_failed")
	r.IncRunFailure("parca", "queue_dir_preflight_failed")
	r.IncRunFailure("parca", "timeout")
	// A different loop is a distinct series (the attribute set is the identity).
	r.IncRunFailure("sharedinbox", "oom")
	// An empty kind must still be counted, bucketed as "other".
	r.IncRunFailure("parca", "")

	mustContain(t, scrape(t, r),
		"# TYPE agentloop_run_failures_total counter",
		`agentloop_run_failures_total{error_kind="queue_dir_preflight_failed",loop="parca"} 2`,
		`agentloop_run_failures_total{error_kind="timeout",loop="parca"} 1`,
		`agentloop_run_failures_total{error_kind="oom",loop="sharedinbox"} 1`,
		`agentloop_run_failures_total{error_kind="other",loop="parca"} 1`,
	)
}

func TestModelUsageExposed(t *testing.T) {
	r := NewRegistry()
	r.RecordModelUsage("acme", modelusage.Usage{Model: "claude-opus-4-5", InputTokens: 10, OutputTokens: 20, CacheReadInputTokens: 300})
	r.RecordModelUsage("acme", modelusage.Usage{Model: "claude-opus-4-5", InputTokens: 5, OutputTokens: 1})
	// A broken-off response counts as an incomplete request.
	r.RecordModelUsage("acme", modelusage.Usage{Model: "anthropic/claude-opus-4.5", InputTokens: 7, Incomplete: true})
	// A model id that is not slug-shaped is bucketed.
	r.RecordModelUsage("acme", modelusage.Usage{Model: "Some Model {x}", OutputTokens: 2})
	// Only Claude models keep their id: a worker picks the model, and on
	// OpenRouter it could cycle through hundreds.
	r.RecordModelUsage("acme", modelusage.Usage{Model: "openai/gpt-5", OutputTokens: 3})

	mustContain(t, scrape(t, r),
		`agentloop_model_proxy_tokens_total{kind="input",loop="acme",model="claude-opus-4-5"} 15`,
		`agentloop_model_proxy_tokens_total{kind="output",loop="acme",model="claude-opus-4-5"} 21`,
		`agentloop_model_proxy_tokens_total{kind="cache_read",loop="acme",model="claude-opus-4-5"} 300`,
		`agentloop_model_proxy_tokens_total{kind="input",loop="acme",model="anthropic/claude-opus-4.5"} 7`,
		`agentloop_model_proxy_tokens_total{kind="output",loop="acme",model="other"} 5`,
		`agentloop_model_proxy_requests_total{complete="true",loop="acme",model="claude-opus-4-5"} 2`,
		`agentloop_model_proxy_requests_total{complete="false",loop="acme",model="anthropic/claude-opus-4.5"} 1`,
	)
}

func TestSanitizeErrorKind(t *testing.T) {
	cases := []struct{ in, want string }{
		{"queue_dir_preflight_failed", "queue_dir_preflight_failed"}, // known slug passes
		{"worker_preflight_failed", "worker_preflight_failed"},
		{"infra", "infra"},
		{"rate_limit", "rate_limit"},
		{"network-preflight-failed", "network-preflight-failed"}, // future hyphen slug passes
		{"", "other"},                                            // empty
		{"Other", "other"},                                       // upper-case rejected
		{"could not read /data/home/.acpx", "other"},             // free text (spaces, slash, dot)
		{"err:12345-abcde-session-6789", "other"},                // embedded id with a colon
		{"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaX", "other"},  // >40 chars
	}
	for _, c := range cases {
		if got := sanitizeErrorKind(c.in); got != c.want {
			t.Errorf("sanitizeErrorKind(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}
