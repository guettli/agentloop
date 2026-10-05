package metrics

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"
)

// exposition scrapes the registry's Prometheus handler.
func exposition(t *testing.T, r *Registry) string {
	t.Helper()
	rec := httptest.NewRecorder()
	r.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body, err := io.ReadAll(rec.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

// TestGoRuntimeMetricsExported is the regression test for a real blind spot:
// the daemon exported no Go runtime metrics at all, so every memory question
// during guettli/agentloop#1452 meant exec-ing into the pod to hand-parse
// /debug/pprof/heap?debug=1, and the allocation RATE -- the number that drove
// three of the fixes -- had to be computed by dividing TotalAlloc by uptime.
//
// Asserts the series are actually in the exposition, not merely that the
// instruments were created: an instrument whose callback never fires looks
// identical to a working one from inside the process.
//
// The names here are copied from a DUMP of this handler's output, not written
// from the Go identifiers. The first cut of this file got five of seven wrong
// by assuming they matched: the Prometheus exporter appends the unit and the
// counter suffix, so `agentloop.go.allocated` + "By" + Counter exports as
// agentloop_go_allocated_bytes_total. PromQL name selectors are exact, so a
// drifted name here is an empty graph, which is the entire failure this file
// exists to prevent. Assert the TYPE too -- a cumulative series exported as a
// gauge emits an OTLP Gauge with no reset semantics on the otelhouse leg.
func TestGoRuntimeMetricsExported(t *testing.T) {
	r := NewRegistry()
	t.Cleanup(func() { _ = r.Shutdown(t.Context()) })
	got := exposition(t, r)

	for name, kind := range map[string]string{
		// The churn signal: rate() of this is what distinguishes "contained
		// the symptom" from "fixed the cause".
		"agentloop_go_allocated_bytes_total": "counter",
		"agentloop_go_freed_bytes_total":     "counter",
		// live vs mapped: the gap is the scavenger story, not a leak.
		"agentloop_go_heap_live_bytes":     "gauge",
		"agentloop_go_sys_bytes":           "gauge",
		"agentloop_go_heap_released_bytes": "gauge",
		// Both CPU legs: the GC FRACTION is the ratio, so the denominator has
		// to ship or the numerator gets misread as a percentage.
		"agentloop_go_gc_cpu_time_seconds_total": "counter",
		"agentloop_go_cpu_time_seconds_total":    "counter",
		"agentloop_go_goroutines":                "gauge",
	} {
		if _, ok := sampleValue(got, name); !ok {
			t.Errorf("%s missing from the exposition", name)
		}
		if want := "# TYPE " + name + " " + kind; !strings.Contains(got, want) {
			t.Errorf("missing %q; a wrong instrument kind breaks rate() on the OTLP leg", want)
		}
	}
}

// TestGoRuntimeMetricsHaveSaneValues: the callback must actually read the
// runtime, not export zeroes. A zero here means the runtime/metrics name
// drifted with a Go version bump, which fails silently because an unknown name
// reads as KindBad.
//
// Covers EVERY uint64-backed series, not a subset. The first cut listed four of
// them, and a mutation breaking the /gc/heap/frees:bytes name passed the whole
// suite green while exporting a permanent zero.
func TestGoRuntimeMetricsHaveSaneValues(t *testing.T) {
	r := NewRegistry()
	t.Cleanup(func() { _ = r.Shutdown(t.Context()) })

	// Allocate something so the counters cannot legitimately be zero, then
	// force a GC. Without the GC, heap_live and freed are legitimately 0 --
	// /gc/heap/live:bytes is defined as what the PREVIOUS GC marked -- so the
	// assertions below would be testing the test, not the code.
	sink := make([][]byte, 0, 64)
	for range 64 {
		sink = append(sink, make([]byte, 64*1024))
	}
	_ = sink
	runtime.GC()

	got := exposition(t, r)
	for _, name := range []string{
		"agentloop_go_allocated_bytes_total",
		"agentloop_go_freed_bytes_total",
		"agentloop_go_heap_live_bytes",
		"agentloop_go_sys_bytes",
		"agentloop_go_gc_cpu_time_seconds_total",
		"agentloop_go_goroutines",
	} {
		v, ok := sampleValue(got, name)
		if !ok {
			t.Errorf("%s not found", name)
			continue
		}
		if v <= 0 {
			t.Errorf("%s = %v; a zero here means the runtime/metrics name drifted and is reading as KindBad", name, v)
		}
	}
}

// TestGoRuntimeMetricsAreNotCrossWired guards the sample-to-instrument mapping,
// which no value assertion can reach: swapping two uint64 series leaves every
// value plausibly non-zero. These two relations are invariants of the runtime,
// so they cannot hold under a swap of either pair.
func TestGoRuntimeMetricsAreNotCrossWired(t *testing.T) {
	r := NewRegistry()
	t.Cleanup(func() { _ = r.Shutdown(t.Context()) })
	sink := make([][]byte, 0, 64)
	for range 64 {
		sink = append(sink, make([]byte, 64*1024))
	}
	_ = sink
	runtime.GC()
	got := exposition(t, r)

	val := func(name string) float64 {
		v, ok := sampleValue(got, name)
		if !ok {
			t.Fatalf("%s not found", name)
		}
		return v
	}
	// Everything mapped from the OS must exceed what live objects occupy.
	if sys, live := val("agentloop_go_sys_bytes"), val("agentloop_go_heap_live_bytes"); sys <= live {
		t.Errorf("sys (%v) <= heap_live (%v): the two are wired to each other's samples", sys, live)
	}
	// Cumulative allocation must exceed cumulative frees.
	if a, f := val("agentloop_go_allocated_bytes_total"), val("agentloop_go_freed_bytes_total"); a <= f {
		t.Errorf("allocated (%v) <= freed (%v): the two are wired to each other's samples", a, f)
	}
	// GC CPU is a strict subset of total CPU.
	if gc, tot := val("agentloop_go_gc_cpu_time_seconds_total"), val("agentloop_go_cpu_time_seconds_total"); gc > tot {
		t.Errorf("gc_cpu_time (%v) > cpu_time (%v): the two are wired to each other's samples", gc, tot)
	}
}

// TestGoMemoryLimitAbsentWhenUnset: the limit series must be ABSENT rather than
// 0 when no GOMEMLIMIT is configured. A 0 makes the documented headroom query
// (sys / memory_limit) evaluate to +Inf, which graphs as "pegged at the limit"
// -- the exact opposite of the truth.
func TestGoMemoryLimitAbsentWhenUnset(t *testing.T) {
	prev := debug.SetMemoryLimit(-1)
	t.Cleanup(func() { debug.SetMemoryLimit(prev) })

	debug.SetMemoryLimit(1 << 62)
	r := NewRegistry()
	t.Cleanup(func() { _ = r.Shutdown(t.Context()) })
	if v, ok := sampleValue(exposition(t, r), "agentloop_go_memory_limit_bytes"); !ok {
		t.Error("memory_limit missing while a limit IS set")
	} else if v != 1<<62 {
		t.Errorf("memory_limit = %v, want %v", v, float64(1<<62))
	}

	debug.SetMemoryLimit(1<<63 - 1) // the "unset" sentinel
	if v, ok := sampleValue(exposition(t, r), "agentloop_go_memory_limit_bytes"); ok {
		t.Errorf("memory_limit present (%v) with no limit set; a 0 or a MaxInt64 here both mislead", v)
	}
}

// TestHeapAllocatedBytesAdvances: the per-sweep allocation counters are deltas
// of this, so a stuck reading silently reports every sweep as allocating
// nothing.
func TestHeapAllocatedBytesAdvances(t *testing.T) {
	before := HeapAllocatedBytes()
	sink := make([][]byte, 0, 32)
	for range 32 {
		sink = append(sink, make([]byte, 128*1024))
	}
	_ = sink
	if after := HeapAllocatedBytes(); after <= before {
		t.Errorf("HeapAllocatedBytes did not advance over 4 MiB of allocation: %d -> %d", before, after)
	}
}

// sampleValue pulls the first value for a metric name out of Prometheus text
// exposition, skipping # HELP/# TYPE lines.
//
// Anchors on the name boundary rather than a bare prefix. A prefix match is
// what let the original name defect ship green: a test asking for
// agentloop_go_allocated_total matched the line
// "agentloop_go_allocated_total_bytes 417776" and reported success for a series
// name that does not exist.
func sampleValue(exposition, name string) (float64, bool) {
	for line := range strings.SplitSeq(exposition, "\n") {
		if strings.HasPrefix(line, "#") {
			continue
		}
		if !strings.HasPrefix(line, name+" ") && !strings.HasPrefix(line, name+"{") {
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
