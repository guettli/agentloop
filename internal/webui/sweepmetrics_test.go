package webui

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/metrics"
)

// TestSweepMetricsMakeTheGateAuditable is the point of the sweep instruments:
// the subscriber gate's premise is "nobody is watching, so skip the sweep", and
// the only way that premise was checked in production was by eyeballing a
// goroutine count (issue #1452). These series make it a query.
//
// Asserts VALUES, not merely presence. Presence-only assertions let two real
// mutations through: deleting the non-skip RecordSubscribers call passed
// because the skip path had already created the gauge series with value 0
// earlier in the same test, which is precisely the "only ever reads zero" bug
// the gauge exists to avoid.
func TestSweepMetricsMakeTheGateAuditable(t *testing.T) {
	s, _ := newTestServer(t)
	reg := metrics.NewRegistry()
	t.Cleanup(func() { _ = reg.Shutdown(t.Context()) })

	now := time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)
	writeAPITestIssue(t, s.cfg.Data.DataDir, "demo", 1, "plan", now)
	p := &Poller{
		Data:    s.cfg.Data,
		Broker:  s.broker,
		Now:     func() time.Time { return now },
		Metrics: reg,
	}

	expo := func() string {
		rec := httptest.NewRecorder()
		reg.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		b, _ := io.ReadAll(rec.Body)
		return string(b)
	}
	mustVal := func(got, name string) float64 {
		t.Helper()
		v, ok := promValue(got, name)
		if !ok {
			t.Fatalf("%s missing from the exposition:\n%s", name, firstLines(got, 40))
		}
		return v
	}

	// No subscriber: the sweep is skipped, and the skip must be visible with
	// the subscriber count that justified it.
	p.pollOnce()
	got := expo()
	if v := mustVal(got, "agentloop_webui_sweep_skipped_total"); v != 1 {
		t.Errorf("sweep_skipped_total = %v, want 1 after one gated sweep", v)
	}
	if v := mustVal(got, "agentloop_webui_sse_subscribers"); v != 0 {
		t.Errorf("sse_subscribers = %v, want 0 on the skip path", v)
	}
	// The skip must not land a zero in the duration histogram: a zero-second
	// observation would drag the latency distribution toward nothing and make
	// a gated daemon look fast rather than idle.
	if v, ok := promValue(got, `agentloop_webui_sweep_duration_seconds_count{sweep="issues"}`); ok && v != 0 {
		t.Errorf(`sweep_duration_seconds_count{sweep="issues"} = %v, want no observation on the skip path`, v)
	}

	// With a subscriber the sweep runs: durations for both sweeps, a non-zero
	// issue count, a non-zero allocation delta, and a subscriber gauge that
	// has stopped reading zero.
	sub := s.broker.Subscribe()
	defer s.broker.Unsubscribe(sub)
	p.pollOnce() // catch-up
	p.pollOnce() // ordinary
	got = expo()

	if v := mustVal(got, "agentloop_webui_sse_subscribers"); v != 1 {
		t.Errorf("sse_subscribers = %v, want 1; the gauge must be written on the non-skip path too", v)
	}
	if v := mustVal(got, `agentloop_webui_sweep_duration_seconds_count{sweep="issues"}`); v != 2 {
		t.Errorf(`duration count{sweep="issues"} = %v, want 2`, v)
	}
	if v := mustVal(got, `agentloop_webui_sweep_duration_seconds_count{sweep="dashboard"}`); v < 2 {
		t.Errorf(`duration count{sweep="dashboard"} = %v, want at least 2`, v)
	}
	if v := mustVal(got, `agentloop_webui_sweep_issues_total{sweep="issues"}`); v != 2 {
		t.Errorf(`sweep_issues_total{sweep="issues"} = %v, want 2 (one issue, two sweeps)`, v)
	}
	// The dashboard sweep must contribute no issue count: its walk happens
	// inside the Data helpers, so a count here would be double-counting.
	if v, ok := promValue(got, `agentloop_webui_sweep_issues_total{sweep="dashboard"}`); ok {
		t.Errorf(`sweep_issues_total{sweep="dashboard"} = %v, want the series absent`, v)
	}
	// The allocation counter is the one that answers the question #1452 is
	// actually about; a zero means the delta is not being taken.
	if v := mustVal(got, `agentloop_webui_sweep_allocated_bytes_total{sweep="issues"}`); v <= 0 {
		t.Errorf(`sweep_allocated_bytes_total{sweep="issues"} = %v, want > 0`, v)
	}
}

// TestSweepMetricsNilRegistry: webui builds a Poller without a registry in
// several tests and in `agentloop serve`, so every recorder must be a no-op
// rather than a panic.
//
// Exercises BOTH branches. The first cut only ever reached the skip path, so
// the nil guard on the non-skip recorders (RecordSubscribers, and RecordSweep
// for the issues sweep) was never actually tested.
func TestSweepMetricsNilRegistry(t *testing.T) {
	s, _ := newTestServer(t)
	now := time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)
	writeAPITestIssue(t, s.cfg.Data.DataDir, "demo", 1, "plan", now)
	p := &Poller{Data: s.cfg.Data, Broker: s.broker, Now: func() time.Time { return now }}

	p.pollOnce() // skip path, Metrics unset

	sub := s.broker.Subscribe()
	defer s.broker.Unsubscribe(sub)
	p.pollOnce() // catch-up path
	p.pollOnce() // ordinary sweep path
}

// promValue reads one value out of Prometheus text exposition. name may carry a
// full label set, e.g. `x_total{sweep="issues"}`. Anchored on the name boundary
// so a prefix cannot match a longer series name -- an unanchored match is what
// let a whole set of wrong series names ship green in internal/metrics.
func promValue(exposition, name string) (float64, bool) {
	for line := range strings.SplitSeq(exposition, "\n") {
		if strings.HasPrefix(line, "#") {
			continue
		}
		if !strings.HasPrefix(line, name+" ") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		var f float64
		if _, err := fmt.Sscan(fields[len(fields)-1], &f); err != nil {
			continue
		}
		return f, true
	}
	return 0, false
}

func firstLines(s string, n int) string {
	lines := strings.Split(s, "\n")
	if len(lines) > n {
		lines = lines[:n]
	}
	return strings.Join(lines, "\n")
}
