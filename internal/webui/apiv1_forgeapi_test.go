package webui

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/forgeapi"
	"github.com/guettli/agentloop/internal/otelstore"
	"github.com/guettli/agentloop/internal/webui/apiv1"
)

// TestGetForgeAPIBudgetNoRegistry: a server started without a metrics
// registry returns 200 with an empty snapshot so the SPA can render the
// dashboard off this endpoint without branching on the response status.
func TestGetForgeAPIBudgetNoRegistry(t *testing.T) {
	s, _ := newTestServer(t)
	w := authedAPI(t, s, http.MethodGet, "/api/v1/forge-api/budget", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	var v apiv1.ForgeAPIBudgetView
	decode(t, w, &v)
	if v.TopOps == nil || v.TopRoutes == nil || v.TopRepos == nil || v.Resources == nil {
		t.Errorf("expected empty slices instead of nil for a null-registry snapshot; got %+v", v)
	}
	if v.TotalCalls != 0 || v.CallsPerHour != 0 {
		t.Errorf("expected zero rates; got %+v", v)
	}
}

// TestGetForgeAPIBudgetReportsRateAndProjection: with a registry wired and
// enough call activity to compute a burn, the endpoint returns a per-resource
// projection and a top-N breakdown.
func TestGetForgeAPIBudgetReportsRateAndProjection(t *testing.T) {
	s, reg := newTestServerWithMetrics(t)
	base := s.now()
	clock := base
	reg.SetClock(func() time.Time { return clock })

	for i := 0; i < 120; i++ {
		reg.RecordCall(forgeapi.CallEvent{
			Method:     "GET",
			Route:      "/repos/{owner}/{repo}/issues",
			Repo:       "foo/bar",
			Loop:       "demo",
			Op:         "tracker.ListIssues",
			StatusCode: 200,
		})
		if i == 60 {
			clock = clock.Add(time.Minute)
		}
	}
	clock = clock.Add(time.Minute)
	reg.RecordRateLimit(forgeapi.RateLimitEvent{
		Repo: "foo/bar", Loop: "demo", Resource: "core",
		Remaining: 800, Limit: 5000, Used: 4200,
	})
	// Freeze the server clock to the same instant so the snapshot window
	// covers the recorded activity.
	s.SetClock(func() time.Time { return clock })

	w := authedAPI(t, s, http.MethodGet, "/api/v1/forge-api/budget", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	var v apiv1.ForgeAPIBudgetView
	decode(t, w, &v)
	if v.TotalCalls != 120 {
		t.Errorf("TotalCalls: got %d, want 120", v.TotalCalls)
	}
	if v.CallsPerHour <= 0 {
		t.Errorf("CallsPerHour should be positive; got %v", v.CallsPerHour)
	}
	if len(v.TopOps) != 1 || v.TopOps[0].Key != "tracker.ListIssues" || v.TopOps[0].Calls != 120 {
		t.Errorf("TopOps: %+v", v.TopOps)
	}
	if len(v.TopRoutes) != 1 || v.TopRoutes[0].Key != "/repos/{owner}/{repo}/issues" {
		t.Errorf("TopRoutes: %+v", v.TopRoutes)
	}
	if len(v.TopRepos) != 1 || v.TopRepos[0].Key != "foo/bar" {
		t.Errorf("TopRepos: %+v", v.TopRepos)
	}
	if len(v.Resources) != 1 {
		t.Fatalf("Resources: got %d, want 1", len(v.Resources))
	}
	res := v.Resources[0]
	if res.Loop != "demo" || res.Repo != "foo/bar" || res.Resource != "core" {
		t.Errorf("Resource labels wrong: %+v", res)
	}
	if res.Remaining != 800 || res.Limit != 5000 || res.Used != 4200 {
		t.Errorf("Resource gauges wrong: %+v", res)
	}
	if res.ProjectedExhaustionSeconds <= 0 {
		t.Errorf("ProjectedExhaustionSeconds should be positive; got %d", res.ProjectedExhaustionSeconds)
	}
}

// TestGetForgeAPIBudgetUnauthenticated: the endpoint sits behind the same
// apiAuth middleware as the rest of /api/v1, so a request without a session
// cookie or bearer token gets 401.
func TestGetForgeAPIBudgetUnauthenticated(t *testing.T) {
	s, _ := newTestServer(t)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/forge-api/budget", nil)
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("status %d, want 401; body=%s", rec.Code, rec.Body.String())
	}
}

// TestGetForgeAPIUsageNoStore: the historical endpoint returns 503 when the
// daemon has no OTelStore wired (CLICKHOUSE_DSN unset), so the SPA renders
// a clean "not configured" state off the response code.
func TestGetForgeAPIUsageNoStore(t *testing.T) {
	s, _ := newTestServer(t)
	w := authedAPI(t, s, http.MethodGet, "/api/v1/forge-api/usage", "")
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %d, want 503; body=%s", w.Code, w.Body.String())
	}
	var e apiv1.Error
	decode(t, w, &e)
	if e.Code == nil || *e.Code != "clickhouse-not-configured" {
		t.Errorf("expected error code clickhouse-not-configured, got %v", e.Code)
	}
}

// TestGetForgeAPIUsageMemoryStore: when the store carries fixture rows the
// endpoint returns them ranked by call count and honours the group-by and
// window query parameters.
func TestGetForgeAPIUsageMemoryStore(t *testing.T) {
	s, _ := newTestServer(t)
	ms := otelstore.NewMemoryStore()
	ms.WriteForgeAPIUsage([]otelstore.ForgeAPIUsageSample{
		{Op: "tracker.ListIssues", Route: "/repos/{owner}/{repo}/issues", Repo: "foo/bar", Loop: "demo", Calls: 500},
		{Op: "tracker.ListIssues", Route: "/repos/{owner}/{repo}/issues", Repo: "foo/baz", Loop: "demo", Calls: 200},
		{Op: "tracker.ListOpenPRsConditional", Route: "/repos/{owner}/{repo}/pulls", Repo: "foo/bar", Loop: "demo", Calls: 300},
		{Op: "", Route: "/user", Repo: "", Loop: "demo", Calls: 42}, // unattributed — should be filtered out
	})
	s.cfg.OTelStore = ms

	w := authedAPI(t, s, http.MethodGet, "/api/v1/forge-api/usage?window=24h&groupBy=op", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	var v apiv1.ForgeAPIUsageView
	decode(t, w, &v)
	if v.Window != "24h" {
		t.Errorf("Window: got %q, want 24h", v.Window)
	}
	if v.GroupBy != "op" {
		t.Errorf("GroupBy: got %q, want op", v.GroupBy)
	}
	if len(v.Rows) != 2 {
		t.Fatalf("Rows: got %d, want 2; %+v", len(v.Rows), v.Rows)
	}
	if v.Rows[0].Key != "tracker.ListIssues" || v.Rows[0].Calls != 700 {
		t.Errorf("Rows[0] = %+v, want tracker.ListIssues/700", v.Rows[0])
	}
	if v.Rows[1].Key != "tracker.ListOpenPRsConditional" || v.Rows[1].Calls != 300 {
		t.Errorf("Rows[1] = %+v, want tracker.ListOpenPRsConditional/300", v.Rows[1])
	}
}

// TestGetForgeAPIUsageGroupByRoute checks the route group-by aggregates
// deltas across repos and returns them ranked descending.
func TestGetForgeAPIUsageGroupByRoute(t *testing.T) {
	s, _ := newTestServer(t)
	ms := otelstore.NewMemoryStore()
	ms.WriteForgeAPIUsage([]otelstore.ForgeAPIUsageSample{
		{Op: "a", Route: "/repos/{owner}/{repo}/issues", Repo: "foo/bar", Loop: "demo", Calls: 100},
		{Op: "b", Route: "/repos/{owner}/{repo}/issues", Repo: "foo/baz", Loop: "demo", Calls: 50},
		{Op: "c", Route: "/repos/{owner}/{repo}/pulls", Repo: "foo/bar", Loop: "demo", Calls: 200},
	})
	s.cfg.OTelStore = ms

	w := authedAPI(t, s, http.MethodGet, "/api/v1/forge-api/usage?groupBy=route", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	var v apiv1.ForgeAPIUsageView
	decode(t, w, &v)
	if v.GroupBy != "route" {
		t.Errorf("GroupBy: got %q, want route", v.GroupBy)
	}
	if len(v.Rows) != 2 {
		t.Fatalf("Rows: got %d, want 2", len(v.Rows))
	}
	if v.Rows[0].Key != "/repos/{owner}/{repo}/pulls" || v.Rows[0].Calls != 200 {
		t.Errorf("Rows[0] = %+v", v.Rows[0])
	}
}

// TestGetForgeAPIUsageUnauthenticated: 401 without a session or bearer token.
func TestGetForgeAPIUsageUnauthenticated(t *testing.T) {
	s, _ := newTestServer(t)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/forge-api/usage", nil)
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("status %d, want 401; body=%s", rec.Code, rec.Body.String())
	}
}
