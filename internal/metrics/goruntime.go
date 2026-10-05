package metrics

import (
	"context"
	"log/slog"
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
//   - allocated: the cumulative allocation counter. Its rate() is "how hard is
//     this process churning", which is what distinguished "GOMEMLIMIT
//     contained the symptom" from "the churn is unchanged" (2.38 GiB/min
//     before the poller gate, 0.64 after). Computing that by hand from two
//     pprof fetches is how it was measured; it should be a query.
//   - heap_live / sys: live set versus mapped footprint. The gap between them
//     (422 MiB mapped against 38 MiB live) is what showed the problem was
//     unreturned spans and the scavenger, not GC keeping up.
//   - gc_cpu_time WITH cpu_time: the GC CPU *fraction* is the ratio of the
//     two. See the comment on mCPUSeconds for why the GC leg alone is not it.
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
// them would bury the handful that answer real questions, and every series
// here is one someone had to obtain by hand during an incident.
//
// On naming: the OTel semantic convention for these is a bare `go.*` prefix
// (go.memory.used, go.goroutine.count, ...; the older process.runtime.go.* is
// deprecated). We keep the `agentloop.` prefix so one scrape namespace covers
// the whole daemon, but the instrument KINDS and the unit strings below follow
// semconv's goconv package, because that is what decides the exported series
// name and whether rate() is sound. Do not change a kind or a unit here
// without re-reading the exposition: see the warning above sweepDuration in
// metrics.go, and note that the Prometheus exporter APPENDS the unit, so
// `agentloop.go.allocated` + unit "By" + Counter becomes
// agentloop_go_allocated_bytes_total. Writing a series name into docs or an
// alert from the Go identifier alone gets it wrong five times out of seven --
// which is exactly what the first cut of this file did. Dump the handler's
// output and copy from that.
const (
	mAllocBytes = "/gc/heap/allocs:bytes"
	mFreedBytes = "/gc/heap/frees:bytes"
	// NOT /memory/classes/heap/objects:bytes. That one is MemStats.HeapAlloc,
	// documented as "live objects AND dead objects that have not yet been
	// marked free by the garbage collector", so on a 2 GiB/min churn machine
	// it sawtooths with GC phase and over-reports the live set by up to 80%
	// depending on where the scrape lands. /gc/heap/live:bytes is the set
	// marked by the previous GC, which is the number the "mapped vs live"
	// comparison needs.
	mHeapLiveBytes = "/gc/heap/live:bytes"
	mSysBytes      = "/memory/classes/total:bytes"
	// Mapped but handed back to the OS. GOMEMLIMIT governs mapped-minus-
	// released, so this is what makes a headroom query exact rather than
	// pessimistic.
	mHeapReleasedBytes = "/memory/classes/heap/released:bytes"
	mGCCPUSeconds      = "/cpu/classes/gc/total:cpu-seconds"
	// The denominator that turns the GC leg into a fraction, and the reason
	// both legs ship. /cpu/classes/* is "GOMAXPROCS integrated over the
	// wall-clock duration this process has been executing for", i.e.
	// CPU-seconds across all Ps -- so rate() of the GC leg alone lands in
	// [0, GOMAXPROCS], not [0, 1]. Reading it as a percentage overstates GC
	// cost by a factor of GOMAXPROCS (8 on the current node). runtime/metrics
	// says it outright: "Compare only with other /cpu/classes metrics."
	mCPUSeconds  = "/cpu/classes/total:cpu-seconds"
	mGoroutines  = "/sched/goroutines:goroutines"
	mMemoryLimit = "/gc/gomemlimit:bytes"
)

// goMetricUnset is the "no limit configured" sentinel for /gc/gomemlimit:bytes
// (math.MaxInt64). The series is left ABSENT in that case rather than reported
// as 0: semconv's go.memory.limit is defined only "if a limit exists", and a 0
// makes the documented headroom ratio evaluate to +Inf, which on a graph reads
// as pegged at the limit -- the exact opposite of the truth.
const goMetricUnset = uint64(1<<63 - 1)

// HeapAllocatedBytes returns the process-wide cumulative count of bytes
// allocated on the heap, i.e. the same counter behind the agentloop.go.allocated
// series. Sampling it either side of a unit of work gives that work's
// allocation, which is the metric this daemon's tuning actually turns on: the
// poller sweep was 85% of total allocation, and the only way that was ever
// measured was two pprof fetches and long division.
//
// Process-wide, so concurrent goroutines leak into any delta. That is
// acceptable where one sweep dominates and the alternative is no number at
// all; it is not a profiler. Costs ~310ns.
func HeapAllocatedBytes() uint64 {
	s := []runtimemetrics.Sample{{Name: mAllocBytes}}
	runtimemetrics.Read(s)
	if s[0].Value.Kind() != runtimemetrics.KindUint64 {
		return 0
	}
	return s[0].Value.Uint64()
}

// goInstrument is one exported runtime series: where to read it and how to
// report it. Table-driven on purpose -- the first cut indexed a shared sample
// slice positionally (read(0), read(1), ...) and consumed it out of order, so
// inserting a metric silently relabelled every series downstream and no test
// noticed heap_live and sys being wired to each other's samples.
type goInstrument struct {
	runtimeName string
	// kind the runtime is expected to report. Checked before observing, so a
	// runtime that changed a metric's representation leaves the series absent
	// instead of panicking in Value.Uint64 on a float sample.
	kind    runtimemetrics.ValueKind
	observe func(o metric.Observer, v runtimemetrics.Value)
}

// registerGoRuntime wires the runtime instruments onto the meter. Errors are
// logged and otherwise ignored: losing a metric must never stop the daemon
// starting.
func registerGoRuntime(m metric.Meter) {
	// Cumulative counters. These MUST be counters, not gauges: the Prometheus
	// leg would survive either (PromQL rate() infers resets from a value
	// decrease and ignores type metadata), but this registry also feeds an
	// OTLP periodic reader into otelhouse, and a gauge instrument emits an
	// OTLP Gauge data point -- no monotonic Sum, no cumulative temporality, no
	// reset semantics, and it lands in the gauge table. semconv builds
	// go.memory.allocated and go.cpu.time as counters for this reason.
	allocated, err1 := m.Int64ObservableCounter("agentloop.go.allocated",
		metric.WithDescription("Cumulative bytes allocated by the Go heap. Take rate() for the allocation rate, which is the churn signal."),
		metric.WithUnit("By"))
	freed, err2 := m.Int64ObservableCounter("agentloop.go.freed",
		metric.WithDescription("Cumulative bytes freed from the Go heap. With allocated it bounds live growth."),
		metric.WithUnit("By"))
	gcCPU, err3 := m.Float64ObservableCounter("agentloop.go.gc_cpu_time",
		metric.WithDescription("Cumulative CPU seconds spent in GC. Divide rate() by rate() of cpu_time for the GC CPU fraction; the rate alone is in [0, GOMAXPROCS]."),
		metric.WithUnit("s"))
	cpu, err4 := m.Float64ObservableCounter("agentloop.go.cpu_time",
		metric.WithDescription("Cumulative CPU seconds available to this process (GOMAXPROCS integrated over wall-clock). The denominator for gc_cpu_time."),
		metric.WithUnit("s"))

	// Point-in-time gauges.
	heapLive, err5 := m.Int64ObservableGauge("agentloop.go.heap_live",
		metric.WithDescription("Heap bytes held by objects marked live by the last GC. Compare with sys: a large gap means mapped-but-unused spans, not a leak."),
		metric.WithUnit("By"))
	sys, err6 := m.Int64ObservableGauge("agentloop.go.sys",
		metric.WithDescription("Total bytes mapped read-write from the OS by the Go runtime. This, minus heap_released, is what GOMEMLIMIT governs."),
		metric.WithUnit("By"))
	released, err7 := m.Int64ObservableGauge("agentloop.go.heap_released",
		metric.WithDescription("Bytes returned to the OS and no longer backed by physical memory. Subtract from sys for the footprint GOMEMLIMIT counts."),
		metric.WithUnit("By"))
	goroutines, err8 := m.Int64ObservableGauge("agentloop.go.goroutines",
		metric.WithDescription("Live goroutines."))
	memLimit, err9 := m.Int64ObservableGauge("agentloop.go.memory_limit",
		metric.WithDescription("GOMEMLIMIT in bytes. Absent when no limit is configured, so a headroom ratio goes absent rather than dividing by zero."),
		metric.WithUnit("By"))
	for name, err := range map[string]error{
		"allocated": err1, "freed": err2, "gc_cpu_time": err3, "cpu_time": err4,
		"heap_live": err5, "sys": err6, "heap_released": err7,
		"goroutines": err8, "memory_limit": err9,
	} {
		logInstrumentErr("agentloop.go."+name, err)
	}

	obsUint := func(inst metric.Int64Observable) func(metric.Observer, runtimemetrics.Value) {
		return func(o metric.Observer, v runtimemetrics.Value) {
			o.ObserveInt64(inst, int64(v.Uint64()))
		}
	}
	obsFloat := func(inst metric.Float64Observable) func(metric.Observer, runtimemetrics.Value) {
		return func(o metric.Observer, v runtimemetrics.Value) {
			o.ObserveFloat64(inst, v.Float64())
		}
	}

	const (
		kindU = runtimemetrics.KindUint64
		kindF = runtimemetrics.KindFloat64
	)
	instruments := []goInstrument{
		{mAllocBytes, kindU, obsUint(allocated)},
		{mFreedBytes, kindU, obsUint(freed)},
		{mHeapLiveBytes, kindU, obsUint(heapLive)},
		{mSysBytes, kindU, obsUint(sys)},
		{mHeapReleasedBytes, kindU, obsUint(released)},
		{mGoroutines, kindU, obsUint(goroutines)},
		{mGCCPUSeconds, kindF, obsFloat(gcCPU)},
		{mCPUSeconds, kindF, obsFloat(cpu)},
		{mMemoryLimit, kindU, func(o metric.Observer, v runtimemetrics.Value) {
			if lim := v.Uint64(); lim != goMetricUnset {
				o.ObserveInt64(memLimit, int64(lim))
			}
		}},
	}

	// Warn at startup if a name is wrong for this Go version. A typo'd
	// runtime/metrics name reads as KindBad forever, and the callback below
	// then SKIPS the observation rather than reporting 0 -- an absent series
	// is diagnosable, whereas a flat 0 on the churn counter reads as "this
	// process is not allocating", the worst false negative available here.
	descs := map[string]bool{}
	for _, d := range runtimemetrics.All() {
		descs[d.Name] = true
	}
	samples := make([]runtimemetrics.Sample, len(instruments))
	for i, inst := range instruments {
		samples[i] = runtimemetrics.Sample{Name: inst.runtimeName}
		if !descs[inst.runtimeName] {
			slog.Warn("metrics: runtime metric unavailable in this Go version; series will be absent",
				"component", "metrics", "metric", inst.runtimeName)
		}
	}

	// runtimemetrics.Read does NOT stop the world (unlike runtime.ReadMemStats)
	// -- it takes only the metrics lock. Measured at ~1.3us for this slice
	// against ~18us for ReadMemStats, so running it per scrape, and once per
	// reader when both the Prometheus handler and the OTLP reader are
	// configured, is free.
	_, err := m.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		runtimemetrics.Read(samples)
		for i, inst := range instruments {
			// Kind mismatch means KindBad (the name drifted) or a changed
			// representation: leave the series absent. See the warning loop
			// above -- a flat 0 would be worse than nothing.
			if samples[i].Value.Kind() == inst.kind {
				inst.observe(o, samples[i].Value)
			}
		}
		return nil
	}, allocated, freed, gcCPU, cpu, heapLive, sys, released, goroutines, memLimit)
	logInstrumentErr("agentloop.go runtime callback", err)
}
