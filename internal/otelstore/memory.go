package otelstore

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"
)

// MemoryStore keeps every span and log record in process memory. It is the
// test fallback for the CI viewer when no ClickHouse backend is configured.
//
// WriteSpans and WriteLogs are concrete helpers tests use to seed fixture
// data — they are deliberately not on the Store interface, because production
// writes go through the OpenTelemetry Collector and are never the daemon's
// responsibility.
type MemoryStore struct {
	mu             sync.Mutex
	spans          map[string]Span // keyed by SpanID
	logs           []LogRecord
	forgeAPIRows   []ForgeAPIUsageSample
	forgeAPISince  time.Time
	forgeAPIActive bool
}

// ForgeAPIUsageSample is one seeded fixture row for MemoryStore's
// ForgeAPIUsage implementation. Tests use WriteForgeAPIUsage to load a set of
// (op, route, repo, loop, calls) samples that stand in for what the OTel
// Collector's Prometheus scrape would have written to ClickHouse.
type ForgeAPIUsageSample struct {
	Op    string
	Route string
	Repo  string
	Loop  string
	Calls int64
}

// NewMemoryStore returns an empty MemoryStore.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{spans: make(map[string]Span)}
}

// WriteSpans seeds spans for tests. Spans with the same SpanID overwrite
// earlier rows so a test can iterate on a fixture without rebuilding it.
func (m *MemoryStore) WriteSpans(_ context.Context, spans []Span) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range spans {
		m.spans[s.SpanID] = s
	}
	return nil
}

// WriteLogs seeds log records for tests.
func (m *MemoryStore) WriteLogs(_ context.Context, logs []LogRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.logs = append(m.logs, logs...)
	return nil
}

// GetTrace implements Store.
func (m *MemoryStore) GetTrace(_ context.Context, traceID string) (Trace, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := Trace{TraceID: traceID}
	for _, s := range m.spans {
		if s.TraceID == traceID {
			out.Spans = append(out.Spans, s)
		}
	}
	if len(out.Spans) == 0 {
		return Trace{}, ErrNotFound
	}
	for _, l := range m.logs {
		if l.TraceID == traceID {
			out.Logs = append(out.Logs, l)
		}
	}
	sort.Slice(out.Spans, func(i, j int) bool { return out.Spans[i].StartTime.Before(out.Spans[j].StartTime) })
	sort.Slice(out.Logs, func(i, j int) bool { return out.Logs[i].Time.Before(out.Logs[j].Time) })
	return out, nil
}

// ListTraces implements Store. Iterates every span once; acceptable because
// MemoryStore is only used in tests.
func (m *MemoryStore) ListTraces(_ context.Context, limit int) ([]TraceSummary, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var roots []Span
	for _, s := range m.spans {
		if s.IsRoot() {
			roots = append(roots, s)
		}
	}
	sort.Slice(roots, func(i, j int) bool { return roots[i].StartTime.After(roots[j].StartTime) })
	if limit > 0 && len(roots) > limit {
		roots = roots[:limit]
	}
	out := make([]TraceSummary, 0, len(roots))
	for _, r := range roots {
		out = append(out, TraceSummary{
			TraceID:     r.TraceID,
			ServiceName: r.ServiceName,
			Name:        r.Name,
			StartTime:   r.StartTime,
			EndTime:     r.EndTime,
			StatusCode:  r.StatusCode,
		})
	}
	return out, nil
}

// Close implements Store.
func (m *MemoryStore) Close() error { return nil }

// WriteForgeAPIUsage seeds a fixture set of forge-API call samples so tests can
// exercise the ForgeAPIUsage read path without a live ClickHouse. Calling this
// flips MemoryStore into "forge-api-usage capable" mode: before the first
// write ForgeAPIUsage reports a "not configured" style error the webui
// handler translates to 503, so a bare MemoryStore mirrors the production
// posture where CLICKHOUSE_DSN is unset.
func (m *MemoryStore) WriteForgeAPIUsage(samples []ForgeAPIUsageSample) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.forgeAPIRows = append(m.forgeAPIRows, samples...)
	m.forgeAPIActive = true
	if m.forgeAPISince.IsZero() {
		m.forgeAPISince = time.Now()
	}
}

// ForgeAPIUsage implements ForgeAPIUsageStore for MemoryStore. The window
// argument is only used to gate the "no data yet" branch; the fixture set is
// treated as if every sample landed inside the window. That is enough for
// unit tests to exercise the group-by / ranking logic without having to seed
// per-minute time series.
func (m *MemoryStore) ForgeAPIUsage(_ context.Context, _ time.Duration, groupBy ForgeAPIUsageGroupBy, limit int) ([]ForgeAPIUsageRow, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.forgeAPIActive {
		return nil, fmt.Errorf("otelstore: forge api usage not configured")
	}
	if limit <= 0 {
		limit = 20
	}
	sums := map[string]int64{}
	for _, s := range m.forgeAPIRows {
		var key string
		switch groupBy {
		case ForgeAPIUsageGroupByOp:
			key = s.Op
		case ForgeAPIUsageGroupByRoute:
			key = s.Route
		case ForgeAPIUsageGroupByRepo:
			key = s.Repo
		case ForgeAPIUsageGroupByLoop:
			key = s.Loop
		default:
			return nil, fmt.Errorf("otelstore: unknown group-by %q", groupBy)
		}
		if key == "" {
			continue
		}
		sums[key] += s.Calls
	}
	out := make([]ForgeAPIUsageRow, 0, len(sums))
	for k, v := range sums {
		if v <= 0 {
			continue
		}
		out = append(out, ForgeAPIUsageRow{Key: k, Calls: v})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Calls != out[j].Calls {
			return out[i].Calls > out[j].Calls
		}
		return out[i].Key < out[j].Key
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}
