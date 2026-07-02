package metrics

import (
	"reflect"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/forgeapi"
)

// TestForgeAPIBudgetSnapshotEmpty: a registry with no calls returns a zero
// snapshot (no series, no burn), not a nil / no-op — the SPA can then render
// off the endpoint unconditionally.
func TestForgeAPIBudgetSnapshotEmpty(t *testing.T) {
	r := NewRegistry()
	snap := r.ForgeAPIBudgetSnapshot(time.Unix(1700000000, 0))
	if snap.TotalCalls != 0 || snap.CallsPerHour != 0 {
		t.Errorf("empty snapshot: got Total=%d, Rate=%v", snap.TotalCalls, snap.CallsPerHour)
	}
	if len(snap.Resources) != 0 {
		t.Errorf("Resources should be empty, got %d", len(snap.Resources))
	}
}

// TestForgeAPIBudgetSnapshotComputesCallsPerHour records ten calls one minute
// apart and asserts the per-hour rate is 60x the raw count when the window is
// 10 minutes — the simple extrapolation the SPA renders.
func TestForgeAPIBudgetSnapshotComputesCallsPerHour(t *testing.T) {
	r := NewRegistry()
	base := time.Unix(1700000000, 0).UTC()
	clock := base
	r.SetClock(func() time.Time { return clock })

	for i := 0; i < 10; i++ {
		r.RecordCall(forgeapi.CallEvent{
			Method: "GET", Route: "/repos/{owner}/{repo}/issues",
			Repo: "foo/bar", Loop: "demo", Op: "tracker.ListIssues",
			StatusCode: 200, Duration: 25 * time.Millisecond,
		})
		clock = clock.Add(time.Minute)
	}
	// Snapshot 30s after the tenth call so the window covers roughly 9.5min.
	snap := r.ForgeAPIBudgetSnapshot(clock.Add(-30 * time.Second))
	if snap.TotalCalls != 10 {
		t.Fatalf("TotalCalls: got %d, want 10", snap.TotalCalls)
	}
	// Rate: 10 calls / 9.5min * 60min ≈ 63 calls/hour. Give a wide tolerance
	// because bucket boundaries snap to minute edges.
	if snap.CallsPerHour < 50 || snap.CallsPerHour > 80 {
		t.Errorf("CallsPerHour outside expected band: %v", snap.CallsPerHour)
	}
	if len(snap.TopOps) != 1 || snap.TopOps[0].Key != "tracker.ListIssues" || snap.TopOps[0].Calls != 10 {
		t.Errorf("TopOps: got %+v", snap.TopOps)
	}
	if len(snap.TopRoutes) != 1 || snap.TopRoutes[0].Key != "/repos/{owner}/{repo}/issues" {
		t.Errorf("TopRoutes: got %+v", snap.TopRoutes)
	}
	if len(snap.TopRepos) != 1 || snap.TopRepos[0].Key != "foo/bar" {
		t.Errorf("TopRepos: got %+v", snap.TopRepos)
	}
}

// TestForgeAPIBudgetSnapshotPairsRateLimitGauge: when both a calls burst and
// a rate-limit gauge exist for the same (loop, repo), the resource entry
// carries the burn rate and a non-zero projection.
func TestForgeAPIBudgetSnapshotPairsRateLimitGauge(t *testing.T) {
	r := NewRegistry()
	base := time.Unix(1700000000, 0).UTC()
	clock := base
	r.SetClock(func() time.Time { return clock })

	// 120 calls over 2 minutes → 3600 calls/hour extrapolated.
	for i := 0; i < 120; i++ {
		r.RecordCall(forgeapi.CallEvent{
			Method: "GET", Route: "/repos/{owner}/{repo}/issues",
			Repo: "foo/bar", Loop: "demo", Op: "tracker.ListIssues",
			StatusCode: 200,
		})
		if i == 60 {
			clock = clock.Add(time.Minute)
		}
	}
	clock = clock.Add(time.Minute)
	r.RecordRateLimit(forgeapi.RateLimitEvent{
		Repo: "foo/bar", Loop: "demo", Resource: "core",
		Remaining: 1000, Limit: 5000, Used: 4000,
	})

	snap := r.ForgeAPIBudgetSnapshot(clock)
	if len(snap.Resources) != 1 {
		t.Fatalf("Resources: got %d, want 1: %+v", len(snap.Resources), snap.Resources)
	}
	res := snap.Resources[0]
	if res.Loop != "demo" || res.Repo != "foo/bar" || res.Resource != "core" {
		t.Errorf("resource labels wrong: %+v", res)
	}
	if res.Remaining != 1000 || res.Limit != 5000 || res.Used != 4000 {
		t.Errorf("resource gauges wrong: %+v", res)
	}
	if res.CallsPerHour < 1000 {
		t.Errorf("CallsPerHour too low: %v", res.CallsPerHour)
	}
	// Remaining=1000, rate≈3600/h → ~1000 seconds until zero.
	if res.ProjectedExhaustionSeconds < 500 || res.ProjectedExhaustionSeconds > 2000 {
		t.Errorf("ProjectedExhaustionSeconds outside band: %d", res.ProjectedExhaustionSeconds)
	}
}

// TestForgeAPIBudgetSnapshotEvictsOldBuckets: writes older than the retention
// window are dropped, so a long-idle daemon's snapshot does not accumulate
// stale traffic.
func TestForgeAPIBudgetSnapshotEvictsOldBuckets(t *testing.T) {
	r := NewRegistry()
	base := time.Unix(1700000000, 0).UTC()
	clock := base
	r.SetClock(func() time.Time { return clock })
	r.RecordCall(forgeapi.CallEvent{
		Method: "GET", Route: "/x", Repo: "a/b", Loop: "l", Op: "op",
		StatusCode: 200,
	})
	// Advance past forgeBudgetWindow + push one more call so the eviction sweep
	// runs and drops the first bucket.
	clock = clock.Add(forgeBudgetWindow + time.Minute)
	r.RecordCall(forgeapi.CallEvent{
		Method: "GET", Route: "/x", Repo: "a/b", Loop: "l", Op: "op",
		StatusCode: 200,
	})
	snap := r.ForgeAPIBudgetSnapshot(clock)
	if snap.TotalCalls != 1 {
		t.Errorf("TotalCalls: got %d, want 1 (older bucket should be evicted)", snap.TotalCalls)
	}
}

// TestShouldWarnRules exercises each trigger of the warning banner
// independently so a future tweak to one rule cannot silently subsume the
// other.
func TestShouldWarnRules(t *testing.T) {
	cases := []struct {
		name string
		in   ForgeAPIResourceBudget
		want bool
	}{
		{
			name: "healthy",
			in:   ForgeAPIResourceBudget{Limit: 5000, Remaining: 4900, ProjectedExhaustionSeconds: 7200},
			want: false,
		},
		{
			name: "remaining under 10% trips",
			in:   ForgeAPIResourceBudget{Limit: 5000, Remaining: 400, ProjectedExhaustionSeconds: 7200},
			want: true,
		},
		{
			name: "projection under 10 minutes trips even when plenty remains",
			in:   ForgeAPIResourceBudget{Limit: 5000, Remaining: 4000, ProjectedExhaustionSeconds: 300},
			want: true,
		},
		{
			name: "zero projection with plenty remaining is fine",
			in:   ForgeAPIResourceBudget{Limit: 5000, Remaining: 4900, ProjectedExhaustionSeconds: 0},
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := shouldWarn(tc.in); got != tc.want {
				t.Errorf("shouldWarn(%+v) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

// TestSplitSeriesRoundTrip proves the tiny label parser matches the format the
// registry writes so ForgeAPIBudgetSnapshot's inverse extraction stays correct.
func TestSplitSeriesRoundTrip(t *testing.T) {
	series := forgeAPIRateLimitMetric + forgeAPIRateLimitLabels("demo", "foo/bar", "core")
	name, labels := splitSeries(series)
	if name != forgeAPIRateLimitMetric {
		t.Errorf("name: got %q", name)
	}
	want := map[string]string{"loop": "demo", "repo": "foo/bar", "resource": "core"}
	if !reflect.DeepEqual(labels, want) {
		t.Errorf("labels: got %+v, want %+v", labels, want)
	}
}
