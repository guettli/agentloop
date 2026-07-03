package webui

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/forgeapi"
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
