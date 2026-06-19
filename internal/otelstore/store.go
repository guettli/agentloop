// Package otelstore persists OpenTelemetry spans and log records produced by
// Dagger CI pipelines.
//
// The package exposes one interface — Store — and two implementations:
//
//   - PostgresStore writes to a PostgreSQL database. The schema is applied at
//     open time, so a fresh database is usable on first connect.
//   - MemoryStore holds everything in memory. It is intended for tests and for
//     the daemon's "DATABASE_URL unset" mode (where the receiver is also
//     disabled, but a few smoke tests still exercise the in-memory path).
//
// The OTLP shape (resource spans, scope spans, log records) is flattened into
// two tables: one row per Span and one row per LogRecord. Resource attributes
// are denormalised onto each row so a single SELECT WHERE trace_id = $1 is
// enough to reconstruct everything the HTML viewer needs.
package otelstore

import (
	"context"
	"errors"
	"time"
)

// Span is one OpenTelemetry span, flattened so each row carries enough resource
// context to be rendered on its own.
type Span struct {
	TraceID            string
	SpanID             string
	ParentSpanID       string
	Name               string
	Kind               int32
	StartTime          time.Time
	EndTime            time.Time
	StatusCode         int32
	StatusMessage      string
	Attributes         map[string]string
	ResourceAttributes map[string]string
	ServiceName        string
}

// IsRoot reports whether s is the root of its trace. The OTLP convention is
// that a root span has an empty (or all-zero) parent span id.
func (s Span) IsRoot() bool { return s.ParentSpanID == "" }

// Duration returns the wall-clock duration covered by the span.
func (s Span) Duration() time.Duration { return s.EndTime.Sub(s.StartTime) }

// LogRecord is one OpenTelemetry log record, flattened the same way Span is.
//
// SpanID may be empty (record not associated with a span); TraceID is also
// optional, but the receiver only persists logs that carry a trace id so the
// viewer always has somewhere to attach them.
type LogRecord struct {
	TraceID            string
	SpanID             string
	Time               time.Time
	SeverityNumber     int32
	SeverityText       string
	Body               string
	Attributes         map[string]string
	ResourceAttributes map[string]string
	ServiceName        string
}

// Trace is the materialised view the HTML viewer renders: every span plus
// every log record that share the trace id.
type Trace struct {
	TraceID string
	Spans   []Span
	Logs    []LogRecord
}

// Root returns the root span of the trace, or false if none was found. A
// trace can briefly have no root in-flight; once the receiver has the
// ExportTraceServiceRequest containing the root, this returns true.
func (t Trace) Root() (Span, bool) {
	for _, s := range t.Spans {
		if s.IsRoot() {
			return s, true
		}
	}
	return Span{}, false
}

// TraceSummary is the per-trace row rendered on the viewer index page. The
// fields come from the root span; if a trace has no root yet (still
// in-flight) the summary is omitted from listings.
type TraceSummary struct {
	TraceID     string
	ServiceName string
	Name        string
	StartTime   time.Time
	EndTime     time.Time
	StatusCode  int32
}

// Store is the persistence interface used by the receiver and viewer. Both
// MemoryStore and PostgresStore implement it.
type Store interface {
	// WriteSpans appends a batch of spans. Repeated calls with the same
	// SpanID overwrite the previous row (upsert) so a re-export from the
	// agent is idempotent.
	WriteSpans(ctx context.Context, spans []Span) error

	// WriteLogs appends a batch of log records. There is no natural unique
	// key on log records, so duplicates are accepted by design — the OTLP
	// sender is expected to deliver each record once.
	WriteLogs(ctx context.Context, logs []LogRecord) error

	// GetTrace returns every span and log row sharing traceID. The slices
	// are sorted by start / time so the viewer renders them in causal order.
	GetTrace(ctx context.Context, traceID string) (Trace, error)

	// ListTraces returns the most recent traces (by root-span start time),
	// newest first. Traces without a root span are skipped.
	ListTraces(ctx context.Context, limit int) ([]TraceSummary, error)

	// PurgeOlderThan deletes every span and log row whose timestamp is
	// strictly before cutoff. Returns the number of rows deleted across
	// both tables.
	PurgeOlderThan(ctx context.Context, cutoff time.Time) (int, error)

	// Close releases any underlying resources. Safe to call multiple times.
	Close() error
}

// ErrNotFound is returned by GetTrace when the trace id is unknown.
var ErrNotFound = errors.New("otelstore: trace not found")
