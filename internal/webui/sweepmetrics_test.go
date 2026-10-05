package webui

import (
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

	// No subscriber: the sweep is skipped and that must be visible.
	p.pollOnce()

	expo := func() string {
		rec := httptest.NewRecorder()
		reg.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		b, _ := io.ReadAll(rec.Body)
		return string(b)
	}
	got := expo()
	for _, want := range []string{
		"agentloop_webui_sweep_skipped",
		"agentloop_webui_sse_subscribers",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("%s missing after a skipped sweep", want)
		}
	}

	// With a subscriber the sweep runs, so its duration must be recorded for
	// both sweeps and the subscriber gauge must stop reading zero.
	sub := s.broker.Subscribe()
	defer s.broker.Unsubscribe(sub)
	p.pollOnce() // catch-up
	p.pollOnce() // ordinary
	got = expo()
	for _, want := range []string{
		`agentloop_webui_sweep_duration_seconds_count{sweep="dashboard"`,
		`agentloop_webui_sweep_duration_seconds_count{sweep="issues"`,
		"agentloop_webui_sweep_issues_total",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("%s missing after a sweep that ran:\n%s", want, firstLines(got, 40))
		}
	}
}

// TestSweepMetricsNilRegistry: webui builds a Poller without a registry in
// several tests and in `agentloop serve`, so every recorder must be a no-op
// rather than a panic.
func TestSweepMetricsNilRegistry(t *testing.T) {
	s, _ := newTestServer(t)
	p := &Poller{Data: s.cfg.Data, Broker: s.broker, Now: time.Now}
	p.pollOnce() // must not panic with Metrics unset
}

func firstLines(s string, n int) string {
	lines := strings.Split(s, "\n")
	if len(lines) > n {
		lines = lines[:n]
	}
	return strings.Join(lines, "\n")
}
