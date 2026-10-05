package metrics

import (
	"context"
	"log/slog"
	"runtime/debug"
	runtimemetrics "runtime/metrics"

	"go.opentelemetry.io/otel/metric"
)

// Go runtime metrics. The daemon exported NONE of these, which made every
// memory question an exec into the pod to fetch and hand-parse
// /debug/pprof/heap?debug=1 -- and made the allocation RATE, the number that
// actually drove three of the fixes in guettli/agentloop#1452, something you
// had to compute by dividing TotalAlloc by the pod's uptime by hand.
//
// These are the exact series that were missing while diagnosing:
//
//   - allocated_total: the cumulative allocation counter. Its rate() is "how
//     hard is this process churning", which is what distinguished "GOMEMLIMIT
//     contained the symptom" from "the churn is unchanged" (2.38 GiB/min
//     before the poller gate, 0.64 after). Computing that by hand from two
//     pprof fetches is how it was measured; it should be a query.
//   - heap_live / sys: live set versus mapped footprint. The gap between them
//     (422 MiB mapped against 38 MiB live) is what showed the problem was
//     unreturned spans and the scavenger, not GC keeping up.
//   - gc_cpu_seconds: rate() gives the GC CPU fraction. Used to prove the
//     GOMEMLIMIT change cost 0.56% CPU rather than causing a death spiral.
//   - goroutines: the only reason the poller gate's "nobody is subscribed"
//     premise was checkable at all was by eyeballing a goroutine count. A
//     subscriber gauge now exists for that (see sweep metrics), but the
//     goroutine count is still the cheap smell test for a leak.
//   - memory_limit: GOMEMLIMIT itself, so usage can be read as a FRACTION of
//     the limit on one graph instead of remembering what the manifest says.
//
// Observable (callback-sampled) rather than recorded: they are properties of
// the runtime at scrape time, not events, so there is nothing to instrument at
// a call site.
//
// Deliberately a short list. runtime/metrics exposes dozens; exporting all of
// them would bury the five that answer real questions, and every series here
// is one someone had to obtain by hand during an incident.
const (
	mAllocBytes     = "/gc/heap/allocs:bytes"
	mHeapLiveBytes  = "/memory/classes/heap/objects:bytes"
	mSysBytes       = "/memory/classes/total:bytes"
	mGCCPUSeconds   = "/cpu/classes/gc/total:cpu-seconds"
	mGoroutines     = "/sched/goroutines:goroutines"
	mHeapFreedBytes = "/gc/heap/frees:bytes"
)

// registerGoRuntime wires the runtime gauges onto the meter. Errors are logged
// and otherwise ignored: losing a metric must never stop the daemon starting.
func registerGoRuntime(m metric.Meter) {
	samples := []runtimemetrics.Sample{
		{Name: mAllocBytes}, {Name: mHeapLiveBytes}, {Name: mSysBytes},
		{Name: mGCCPUSeconds}, {Name: mGoroutines}, {Name: mHeapFreedBytes},
	}
	// Fail loudly-ish at startup if a name is wrong for this Go version: a
	// typo'd runtime/metrics name silently reads as KindBad forever otherwise.
	descs := map[string]bool{}
	for _, d := range runtimemetrics.All() {
		descs[d.Name] = true
	}
	for _, s := range samples {
		if !descs[s.Name] {
			slog.Warn("metrics: runtime metric unavailable in this Go version; series will be absent",
				"component", "metrics", "metric", s.Name)
		}
	}

	allocated, err1 := m.Int64ObservableGauge("agentloop.go.allocated_total",
		metric.WithDescription("Cumulative bytes allocated by the Go heap. Take rate() for the allocation rate, which is the churn signal."),
		metric.WithUnit("By"))
	freed, err2 := m.Int64ObservableGauge("agentloop.go.freed_total",
		metric.WithDescription("Cumulative bytes freed from the Go heap. With allocated_total it bounds live growth."),
		metric.WithUnit("By"))
	heapLive, err3 := m.Int64ObservableGauge("agentloop.go.heap_live",
		metric.WithDescription("Live heap bytes. Compare with sys: a large gap means mapped-but-unused spans, not a leak."),
		metric.WithUnit("By"))
	sys, err4 := m.Int64ObservableGauge("agentloop.go.sys",
		metric.WithDescription("Total bytes obtained from the OS by the Go runtime."),
		metric.WithUnit("By"))
	gcCPU, err5 := m.Float64ObservableGauge("agentloop.go.gc_cpu_seconds_total",
		metric.WithDescription("Cumulative CPU seconds spent in GC. Take rate() for the GC CPU fraction."),
		metric.WithUnit("s"))
	goroutines, err6 := m.Int64ObservableGauge("agentloop.go.goroutines",
		metric.WithDescription("Live goroutines."))
	memLimit, err7 := m.Int64ObservableGauge("agentloop.go.memory_limit",
		metric.WithDescription("GOMEMLIMIT in bytes, or 0 when unset. Lets usage be read as a fraction of the limit."),
		metric.WithUnit("By"))
	for name, err := range map[string]error{
		"allocated_total": err1, "freed_total": err2, "heap_live": err3, "sys": err4,
		"gc_cpu_seconds_total": err5, "goroutines": err6, "memory_limit": err7,
	} {
		logInstrumentErr("agentloop.go."+name, err)
	}

	_, err := m.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		runtimemetrics.Read(samples)
		read := func(i int) uint64 {
			if samples[i].Value.Kind() == runtimemetrics.KindUint64 {
				return samples[i].Value.Uint64()
			}
			return 0
		}
		o.ObserveInt64(allocated, int64(read(0)))
		o.ObserveInt64(heapLive, int64(read(1)))
		o.ObserveInt64(sys, int64(read(2)))
		if samples[3].Value.Kind() == runtimemetrics.KindFloat64 {
			o.ObserveFloat64(gcCPU, samples[3].Value.Float64())
		}
		o.ObserveInt64(goroutines, int64(read(4)))
		o.ObserveInt64(freed, int64(read(5)))
		// SetMemoryLimit(-1) is a read, not a write: it returns the current
		// limit without changing it. math.MaxInt64 is the "unset" sentinel,
		// reported as 0 so a graph does not get a 8-exabyte axis.
		limit := debug.SetMemoryLimit(-1)
		if limit == 1<<63-1 {
			limit = 0
		}
		o.ObserveInt64(memLimit, limit)
		return nil
	}, allocated, freed, heapLive, sys, gcCPU, goroutines, memLimit)
	logInstrumentErr("agentloop.go runtime callback", err)
}
