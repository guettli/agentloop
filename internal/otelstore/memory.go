package otelstore

import (
	"context"
	"sort"
	"sync"
	"time"
)

// MemoryStore keeps every span and log record in process memory. Used by tests
// (no Postgres dependency) and as a tiny smoke-test surface for the receiver.
type MemoryStore struct {
	mu    sync.Mutex
	spans map[string]Span // keyed by SpanID
	logs  []LogRecord
}

// NewMemoryStore returns an empty MemoryStore.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{spans: make(map[string]Span)}
}

// WriteSpans implements Store. Spans with the same SpanID overwrite earlier
// rows so re-exports stay idempotent.
func (m *MemoryStore) WriteSpans(_ context.Context, spans []Span) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range spans {
		m.spans[s.SpanID] = s
	}
	return nil
}

// WriteLogs implements Store.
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
// MemoryStore is only used in tests and for small smoke runs.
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

// PurgeOlderThan implements Store.
func (m *MemoryStore) PurgeOlderThan(_ context.Context, cutoff time.Time) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	deleted := 0
	for id, s := range m.spans {
		if s.StartTime.Before(cutoff) {
			delete(m.spans, id)
			deleted++
		}
	}
	kept := m.logs[:0]
	for _, l := range m.logs {
		if l.Time.Before(cutoff) {
			deleted++
			continue
		}
		kept = append(kept, l)
	}
	m.logs = kept
	return deleted, nil
}

// Close implements Store.
func (m *MemoryStore) Close() error { return nil }
