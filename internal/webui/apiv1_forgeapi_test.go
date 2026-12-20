package webui

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/forgeapi"
	"github.com/guettli/agentloop/internal/forgeusage"
	"github.com/guettli/agentloop/internal/webui/apiv1"
)

// stubUsageStore is this package's fake forgeusage.Store. The real ranking and
// aggregation happen in VictoriaMetrics (MetricsQL), not in the handler, so the stub just
// serves canned per-group-by rows and records the arguments it was handed —
// which is exactly the handler contract these tests are about: forward the
// window/group-by/limit to the store, then echo the effective params back and
// pass the rows through in order.
type stubUsageStore struct {
	rows map[forgeusage.GroupBy][]forgeusage.Row
	err  error

	gotWindow  time.Duration
	gotGroupBy forgeusage.GroupBy
	gotLimit   int
}

func (s *stubUsageStore) ForgeAPIUsage(_ context.Context, window time.Duration, groupBy forgeusage.GroupBy, limit int) ([]forgeusage.Row, error) {
	s.gotWindow, s.gotGroupBy, s.gotLimit = window, groupBy, limit
	if s.err != nil {
		return nil, s.err
	}
	return s.rows[groupBy], nil
}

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

	for i := range 120 {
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
// daemon has no forge-usage store wired (VICTORIAMETRICS_URL unset), so the SPA renders
// a clean "not configured" state off the response code.
func TestGetForgeAPIUsageNoStore(t *testing.T) {
	s, _ := newTestServer(t)
	w := authedAPI(t, s, http.MethodGet, "/api/v1/forge-api/usage", "")
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %d, want 503; body=%s", w.Code, w.Body.String())
	}
	var e apiv1.Error
	decode(t, w, &e)
	if e.Code == nil || *e.Code != "usage-store-not-configured" {
		t.Errorf("expected error code usage-store-not-configured, got %v", e.Code)
	}
}

// TestGetForgeAPIUsageWithStore: when the store carries rows the endpoint
// returns them ranked by call count and honours the group-by and window query
// parameters — both echoed back on the view and forwarded to the store.
func TestGetForgeAPIUsageWithStore(t *testing.T) {
	s, _ := newTestServer(t)
	ms := &stubUsageStore{rows: map[forgeusage.GroupBy][]forgeusage.Row{
		forgeusage.GroupByOp: {
			{Key: "tracker.ListIssues", Calls: 700},
			{Key: "tracker.ListOpenPRsConditional", Calls: 300},
		},
	}}
	s.cfg.ForgeUsage = ms

	w := authedAPI(t, s, http.MethodGet, "/api/v1/forge-api/usage?window=24h&groupBy=op", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	if ms.gotWindow != 24*time.Hour {
		t.Errorf("store window: got %v, want 24h", ms.gotWindow)
	}
	if ms.gotGroupBy != forgeusage.GroupByOp {
		t.Errorf("store groupBy: got %q, want op", ms.gotGroupBy)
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

// TestGetForgeAPIUsageGroupByRoute checks the route group-by reaches the store
// and its rows are passed through ranked descending. With no window param the
// handler must fall back to the 24h default.
func TestGetForgeAPIUsageGroupByRoute(t *testing.T) {
	s, _ := newTestServer(t)
	ms := &stubUsageStore{rows: map[forgeusage.GroupBy][]forgeusage.Row{
		forgeusage.GroupByRoute: {
			{Key: "/repos/{owner}/{repo}/pulls", Calls: 200},
			{Key: "/repos/{owner}/{repo}/issues", Calls: 150},
		},
	}}
	s.cfg.ForgeUsage = ms

	w := authedAPI(t, s, http.MethodGet, "/api/v1/forge-api/usage?groupBy=route", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	if ms.gotGroupBy != forgeusage.GroupByRoute {
		t.Errorf("store groupBy: got %q, want route", ms.gotGroupBy)
	}
	if ms.gotWindow != 24*time.Hour {
		t.Errorf("store window: got %v, want the 24h default", ms.gotWindow)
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

// TestGetForgeAPIUsageStoreError: a store that fails the query (bad URL, dead
// VictoriaMetrics, no samples ingested yet) also 503s with the same error code, so
// the SPA branches on the response code rather than the message body.
func TestGetForgeAPIUsageStoreError(t *testing.T) {
	s, _ := newTestServer(t)
	s.cfg.ForgeUsage = &stubUsageStore{err: errors.New("forgeusage: forge api usage not configured")}

	w := authedAPI(t, s, http.MethodGet, "/api/v1/forge-api/usage", "")
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %d, want 503; body=%s", w.Code, w.Body.String())
	}
	var e apiv1.Error
	decode(t, w, &e)
	if e.Code == nil || *e.Code != "usage-store-not-configured" {
		t.Errorf("expected error code usage-store-not-configured, got %v", e.Code)
	}
}

// TestGetForgeAPIUsageTimeout: a store call that outlives the handler's
// query deadline surfaces as a distinct 504 + usage-store-timeout code, not
// the catch-all 503 that would mislabel a slow store as "not configured"
// (issue #1018).
func TestGetForgeAPIUsageTimeout(t *testing.T) {
	restore := forgeUsageQueryTimeout
	forgeUsageQueryTimeout = 20 * time.Millisecond
	t.Cleanup(func() { forgeUsageQueryTimeout = restore })

	s, _ := newTestServer(t)
	s.cfg.ForgeUsage = blockingUsageStore{}

	w := authedAPI(t, s, http.MethodGet, "/api/v1/forge-api/usage", "")
	if w.Code != http.StatusGatewayTimeout {
		t.Fatalf("status %d, want 504; body=%s", w.Code, w.Body.String())
	}
	var e apiv1.Error
	decode(t, w, &e)
	if e.Code == nil || *e.Code != "usage-store-timeout" {
		t.Errorf("expected error code usage-store-timeout, got %v", e.Code)
	}
}

// blockingUsageStore models a metric store that never answers: ForgeAPIUsage
// blocks until the handler's context deadline fires, then returns that error.
type blockingUsageStore struct{}

func (blockingUsageStore) ForgeAPIUsage(ctx context.Context, _ time.Duration, _ forgeusage.GroupBy, _ int) ([]forgeusage.Row, error) {
	<-ctx.Done()
	return nil, ctx.Err()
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
