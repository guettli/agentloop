package metrics

import (
	"strings"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/forgeapi"
)

func TestRecordCallEmitsCounterAndHistogram(t *testing.T) {
	r := NewRegistry()
	get := forgeapi.CallEvent{
		Method:     "GET",
		Route:      "/repos/{owner}/{repo}/issues/{n}",
		Repo:       "foo/bar",
		Loop:       "agentloop",
		Op:         "tracker.GetIssue",
		StatusCode: 200,
		Duration:   25 * time.Millisecond,
	}
	r.RecordCall(get)
	get.Duration = 30 * time.Millisecond
	r.RecordCall(get)
	r.RecordCall(forgeapi.CallEvent{
		Method:     "POST",
		Route:      "/repos/{owner}/{repo}/pulls",
		Repo:       "foo/bar",
		Loop:       "agentloop",
		Op:         "tracker.CreatePR",
		StatusCode: 422,
		Duration:   1500 * time.Millisecond,
	})

	mustContain(t, scrape(t, r),
		`# TYPE agentloop_forge_api_requests_total counter`,
		`agentloop_forge_api_requests_total{loop="agentloop",method="GET",op="tracker.GetIssue",repo="foo/bar",route="/repos/{owner}/{repo}/issues/{n}",status="200"} 2`,
		`agentloop_forge_api_requests_total{loop="agentloop",method="POST",op="tracker.CreatePR",repo="foo/bar",route="/repos/{owner}/{repo}/pulls",status="422"} 1`,
		`# TYPE agentloop_forge_api_duration_seconds histogram`,
		`agentloop_forge_api_duration_seconds_bucket{loop="agentloop",method="GET",repo="foo/bar",route="/repos/{owner}/{repo}/issues/{n}",le="0.05"} 2`,
		`agentloop_forge_api_duration_seconds_count{loop="agentloop",method="GET",repo="foo/bar",route="/repos/{owner}/{repo}/issues/{n}"} 2`,
		`agentloop_forge_api_duration_seconds_bucket{loop="agentloop",method="POST",repo="foo/bar",route="/repos/{owner}/{repo}/pulls",le="+Inf"} 1`,
	)
}

func TestRecordCallNetworkErrorReportedAsErrorStatus(t *testing.T) {
	r := NewRegistry()
	r.RecordCall(forgeapi.CallEvent{
		Method:   "GET",
		Route:    "/repos/{owner}/{repo}/issues",
		Repo:     "foo/bar",
		Loop:     "agentloop",
		Op:       "tracker.ListIssues",
		Duration: time.Second,
		// StatusCode left zero — transport error before a response.
	})
	mustContain(t, scrape(t, r),
		`agentloop_forge_api_requests_total{loop="agentloop",method="GET",op="tracker.ListIssues",repo="foo/bar",route="/repos/{owner}/{repo}/issues",status="error"} 1`)
}

func TestRecordRateLimitEmitsGauges(t *testing.T) {
	r := NewRegistry()
	r.RecordRateLimit(forgeapi.RateLimitEvent{
		Repo: "foo/bar", Loop: "agentloop", Resource: "core",
		Remaining: 4321, Limit: 5000, Used: 679,
	})
	// A gauge tracks the latest reading, not a sum.
	r.RecordRateLimit(forgeapi.RateLimitEvent{
		Repo: "foo/bar", Loop: "agentloop", Resource: "core",
		Remaining: 4200, Limit: 5000, Used: 800,
	})

	mustContain(t, scrape(t, r),
		`# TYPE agentloop_forge_api_ratelimit_remaining gauge`,
		`agentloop_forge_api_ratelimit_remaining{loop="agentloop",repo="foo/bar",resource="core"} 4200`,
		`agentloop_forge_api_ratelimit_limit{loop="agentloop",repo="foo/bar",resource="core"} 5000`,
		`agentloop_forge_api_ratelimit_used{loop="agentloop",repo="foo/bar",resource="core"} 800`,
	)
}

func TestRecordRateLimitNoBudgetIgnored(t *testing.T) {
	r := NewRegistry()
	r.RecordRateLimit(forgeapi.RateLimitEvent{Repo: "foo/bar", Loop: "agentloop"}) // zero Limit
	if out := scrape(t, r); strings.Contains(out, "agentloop_forge_api_ratelimit_remaining") {
		t.Errorf("zero-budget event should not emit a series\n%s", out)
	}
}

func TestRecordCacheCountsHitMiss(t *testing.T) {
	r := NewRegistry()
	r.RecordCache("list_open_prs", "miss")
	r.RecordCache("list_open_prs", "hit")
	r.RecordCache("list_open_prs", "hit")
	r.RecordCache("list_workflow_runs", "hit")

	mustContain(t, scrape(t, r),
		`# TYPE agentloop_forge_api_cache_total counter`,
		`agentloop_forge_api_cache_total{cache="list_open_prs",result="hit"} 2`,
		`agentloop_forge_api_cache_total{cache="list_open_prs",result="miss"} 1`,
		`agentloop_forge_api_cache_total{cache="list_workflow_runs",result="hit"} 1`,
	)
}

func TestRegistryImplementsObserver(t *testing.T) {
	// Compile-time check covered by the var _ assignment in metrics.go; this
	// runtime check guards against a future refactor that breaks the contract.
	var _ forgeapi.Observer = NewRegistry()
}
