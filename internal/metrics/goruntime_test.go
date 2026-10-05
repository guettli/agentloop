package metrics

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestGoRuntimeMetricsExported is the regression test for a real blind spot:
// the daemon exported no Go runtime metrics at all, so every memory question
// during guettli/agentloop#1452 meant exec-ing into the pod to hand-parse
// /debug/pprof/heap?debug=1, and the allocation RATE -- the number that drove
// three of the fixes -- had to be computed by dividing TotalAlloc by uptime.
//
// Asserts the series are actually in the exposition, not merely that the
// instruments were created: an instrument whose callback never fires looks
// identical to a working one from inside the process.
func TestGoRuntimeMetricsExported(t *testing.T) {
	r := NewRegistry()
	t.Cleanup(func() { _ = r.Shutdown(t.Context()) })

	rec := httptest.NewRecorder()
	r.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body, err := io.ReadAll(rec.Body)
	if err != nil {
		t.Fatal(err)
	}
	got := string(body)

	for _, want := range []string{
		// The churn signal: rate() of this is what distinguishes "contained
		// the symptom" from "fixed the cause".
		"agentloop_go_allocated_total",
		"agentloop_go_freed_total",
		// live vs mapped: the gap is the scavenger story, not a leak.
		"agentloop_go_heap_live",
		"agentloop_go_sys",
		// rate() of this is the GC CPU fraction.
		"agentloop_go_gc_cpu_seconds_total",
		"agentloop_go_goroutines",
		// GOMEMLIMIT, so usage reads as a fraction of the limit.
		"agentloop_go_memory_limit",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("%s missing from the exposition", want)
		}
	}
}

// TestGoRuntimeMetricsHaveSaneValues: the callback must actually read the
// runtime, not export zeroes. A zero heap or zero allocation total means the
// runtime/metrics names drifted with a Go version bump -- which fails silently,
// since an unknown name reads as KindBad rather than erroring.
func TestGoRuntimeMetricsHaveSaneValues(t *testing.T) {
	r := NewRegistry()
	t.Cleanup(func() { _ = r.Shutdown(t.Context()) })

	// Allocate something so the counters cannot legitimately be zero.
	sink := make([][]byte, 0, 64)
	for range 64 {
		sink = append(sink, make([]byte, 64*1024))
	}
	_ = sink

	rec := httptest.NewRecorder()
	r.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body, _ := io.ReadAll(rec.Body)

	for _, name := range []string{
		"agentloop_go_allocated_total",
		"agentloop_go_heap_live",
		"agentloop_go_sys",
		"agentloop_go_goroutines",
	} {
		v, ok := sampleValue(string(body), name)
		if !ok {
			t.Errorf("%s not found", name)
			continue
		}
		if v <= 0 {
			t.Errorf("%s = %v; a zero here means the runtime/metrics name drifted and is reading as KindBad", name, v)
		}
	}
}

// sampleValue pulls the first value for a metric name out of Prometheus text
// exposition, skipping # HELP/# TYPE lines.
func sampleValue(exposition, name string) (float64, bool) {
	for line := range strings.SplitSeq(exposition, "\n") {
		if strings.HasPrefix(line, "#") || !strings.HasPrefix(line, name) {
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
