package otelstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"time"

	_ "github.com/lib/pq" // registers the "postgres" driver with database/sql
)

// pgSchema is applied at open time. CREATE TABLE IF NOT EXISTS keeps OpenPostgres
// idempotent so a daemon restart against an existing database is a no-op.
const pgSchema = `
CREATE TABLE IF NOT EXISTS otel_spans (
    span_id              TEXT PRIMARY KEY,
    trace_id             TEXT NOT NULL,
    parent_span_id       TEXT NOT NULL DEFAULT '',
    name                 TEXT NOT NULL,
    kind                 SMALLINT NOT NULL DEFAULT 0,
    start_time_unix_nano BIGINT NOT NULL,
    end_time_unix_nano   BIGINT NOT NULL,
    status_code          SMALLINT NOT NULL DEFAULT 0,
    status_message       TEXT NOT NULL DEFAULT '',
    attributes           JSONB NOT NULL DEFAULT '{}'::JSONB,
    resource_attributes  JSONB NOT NULL DEFAULT '{}'::JSONB,
    service_name         TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS otel_spans_trace_id_idx       ON otel_spans (trace_id);
CREATE INDEX IF NOT EXISTS otel_spans_start_idx          ON otel_spans (start_time_unix_nano);
CREATE INDEX IF NOT EXISTS otel_spans_root_start_idx     ON otel_spans (start_time_unix_nano DESC) WHERE parent_span_id = '';

CREATE TABLE IF NOT EXISTS otel_logs (
    id                   BIGSERIAL PRIMARY KEY,
    trace_id             TEXT NOT NULL DEFAULT '',
    span_id              TEXT NOT NULL DEFAULT '',
    time_unix_nano       BIGINT NOT NULL,
    severity_number      SMALLINT NOT NULL DEFAULT 0,
    severity_text        TEXT NOT NULL DEFAULT '',
    body                 TEXT NOT NULL DEFAULT '',
    attributes           JSONB NOT NULL DEFAULT '{}'::JSONB,
    resource_attributes  JSONB NOT NULL DEFAULT '{}'::JSONB,
    service_name         TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS otel_logs_trace_id_idx ON otel_logs (trace_id, time_unix_nano);
CREATE INDEX IF NOT EXISTS otel_logs_time_idx     ON otel_logs (time_unix_nano);
`

// PostgresStore persists OTLP data in a PostgreSQL database. Open with
// OpenPostgres, which dials the DSN and applies pgSchema. The driver is
// github.com/lib/pq, registered as "postgres".
type PostgresStore struct {
	db *sql.DB
}

// OpenPostgres dials dsn, applies the schema, and returns a PostgresStore.
// dsn is the libpq connection string (e.g. postgres://user:pass@host/db).
func OpenPostgres(ctx context.Context, dsn string) (*PostgresStore, error) {
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		return nil, fmt.Errorf("otelstore: open postgres: %w", err)
	}
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("otelstore: ping postgres: %w", err)
	}
	if _, err := db.ExecContext(ctx, pgSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("otelstore: apply schema: %w", err)
	}
	return &PostgresStore{db: db}, nil
}

// Close implements Store.
func (p *PostgresStore) Close() error {
	if p == nil || p.db == nil {
		return nil
	}
	return p.db.Close()
}

// WriteSpans implements Store. Each span is upserted by span_id so a re-export
// of the same batch is idempotent.
func (p *PostgresStore) WriteSpans(ctx context.Context, spans []Span) error {
	if len(spans) == 0 {
		return nil
	}
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("otelstore: begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.PrepareContext(ctx, `
INSERT INTO otel_spans
    (span_id, trace_id, parent_span_id, name, kind,
     start_time_unix_nano, end_time_unix_nano,
     status_code, status_message,
     attributes, resource_attributes, service_name)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)
ON CONFLICT (span_id) DO UPDATE SET
    trace_id             = EXCLUDED.trace_id,
    parent_span_id       = EXCLUDED.parent_span_id,
    name                 = EXCLUDED.name,
    kind                 = EXCLUDED.kind,
    start_time_unix_nano = EXCLUDED.start_time_unix_nano,
    end_time_unix_nano   = EXCLUDED.end_time_unix_nano,
    status_code          = EXCLUDED.status_code,
    status_message       = EXCLUDED.status_message,
    attributes           = EXCLUDED.attributes,
    resource_attributes  = EXCLUDED.resource_attributes,
    service_name         = EXCLUDED.service_name
`)
	if err != nil {
		return fmt.Errorf("otelstore: prepare span upsert: %w", err)
	}
	defer func() { _ = stmt.Close() }()
	for _, s := range spans {
		attrs, err := encodeAttrs(s.Attributes)
		if err != nil {
			return err
		}
		resAttrs, err := encodeAttrs(s.ResourceAttributes)
		if err != nil {
			return err
		}
		if _, err := stmt.ExecContext(ctx,
			s.SpanID, s.TraceID, s.ParentSpanID, s.Name, s.Kind,
			s.StartTime.UnixNano(), s.EndTime.UnixNano(),
			s.StatusCode, s.StatusMessage,
			attrs, resAttrs, s.ServiceName,
		); err != nil {
			return fmt.Errorf("otelstore: insert span %s: %w", s.SpanID, err)
		}
	}
	return tx.Commit()
}

// WriteLogs implements Store.
func (p *PostgresStore) WriteLogs(ctx context.Context, logs []LogRecord) error {
	if len(logs) == 0 {
		return nil
	}
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("otelstore: begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.PrepareContext(ctx, `
INSERT INTO otel_logs
    (trace_id, span_id, time_unix_nano,
     severity_number, severity_text, body,
     attributes, resource_attributes, service_name)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)
`)
	if err != nil {
		return fmt.Errorf("otelstore: prepare log insert: %w", err)
	}
	defer func() { _ = stmt.Close() }()
	for _, l := range logs {
		attrs, err := encodeAttrs(l.Attributes)
		if err != nil {
			return err
		}
		resAttrs, err := encodeAttrs(l.ResourceAttributes)
		if err != nil {
			return err
		}
		if _, err := stmt.ExecContext(ctx,
			l.TraceID, l.SpanID, l.Time.UnixNano(),
			l.SeverityNumber, l.SeverityText, l.Body,
			attrs, resAttrs, l.ServiceName,
		); err != nil {
			return fmt.Errorf("otelstore: insert log: %w", err)
		}
	}
	return tx.Commit()
}

// GetTrace implements Store.
func (p *PostgresStore) GetTrace(ctx context.Context, traceID string) (Trace, error) {
	out := Trace{TraceID: traceID}
	rows, err := p.db.QueryContext(ctx, `
SELECT span_id, parent_span_id, name, kind,
       start_time_unix_nano, end_time_unix_nano,
       status_code, status_message,
       attributes, resource_attributes, service_name
FROM otel_spans
WHERE trace_id = $1
ORDER BY start_time_unix_nano
`, traceID)
	if err != nil {
		return Trace{}, fmt.Errorf("otelstore: query spans: %w", err)
	}
	for rows.Next() {
		var s Span
		s.TraceID = traceID
		var startNs, endNs int64
		var attrs, resAttrs []byte
		if err := rows.Scan(
			&s.SpanID, &s.ParentSpanID, &s.Name, &s.Kind,
			&startNs, &endNs,
			&s.StatusCode, &s.StatusMessage,
			&attrs, &resAttrs, &s.ServiceName,
		); err != nil {
			_ = rows.Close()
			return Trace{}, fmt.Errorf("otelstore: scan span: %w", err)
		}
		s.StartTime = time.Unix(0, startNs).UTC()
		s.EndTime = time.Unix(0, endNs).UTC()
		s.Attributes = decodeAttrs(attrs)
		s.ResourceAttributes = decodeAttrs(resAttrs)
		out.Spans = append(out.Spans, s)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return Trace{}, fmt.Errorf("otelstore: iter spans: %w", err)
	}
	_ = rows.Close()

	if len(out.Spans) == 0 {
		return Trace{}, ErrNotFound
	}

	lrows, err := p.db.QueryContext(ctx, `
SELECT span_id, time_unix_nano,
       severity_number, severity_text, body,
       attributes, resource_attributes, service_name
FROM otel_logs
WHERE trace_id = $1
ORDER BY time_unix_nano
`, traceID)
	if err != nil {
		return Trace{}, fmt.Errorf("otelstore: query logs: %w", err)
	}
	defer func() { _ = lrows.Close() }()
	for lrows.Next() {
		var l LogRecord
		l.TraceID = traceID
		var tsNs int64
		var attrs, resAttrs []byte
		if err := lrows.Scan(
			&l.SpanID, &tsNs,
			&l.SeverityNumber, &l.SeverityText, &l.Body,
			&attrs, &resAttrs, &l.ServiceName,
		); err != nil {
			return Trace{}, fmt.Errorf("otelstore: scan log: %w", err)
		}
		l.Time = time.Unix(0, tsNs).UTC()
		l.Attributes = decodeAttrs(attrs)
		l.ResourceAttributes = decodeAttrs(resAttrs)
		out.Logs = append(out.Logs, l)
	}
	if err := lrows.Err(); err != nil {
		return Trace{}, fmt.Errorf("otelstore: iter logs: %w", err)
	}
	return out, nil
}

// ListTraces implements Store. Only root spans contribute to the summary so
// in-flight traces (root not yet exported) stay out of the index.
func (p *PostgresStore) ListTraces(ctx context.Context, limit int) ([]TraceSummary, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := p.db.QueryContext(ctx, `
SELECT trace_id, service_name, name,
       start_time_unix_nano, end_time_unix_nano, status_code
FROM otel_spans
WHERE parent_span_id = ''
ORDER BY start_time_unix_nano DESC
LIMIT $1
`, limit)
	if err != nil {
		return nil, fmt.Errorf("otelstore: list traces: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []TraceSummary
	for rows.Next() {
		var t TraceSummary
		var startNs, endNs int64
		if err := rows.Scan(
			&t.TraceID, &t.ServiceName, &t.Name,
			&startNs, &endNs, &t.StatusCode,
		); err != nil {
			return nil, fmt.Errorf("otelstore: scan trace summary: %w", err)
		}
		t.StartTime = time.Unix(0, startNs).UTC()
		t.EndTime = time.Unix(0, endNs).UTC()
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("otelstore: iter trace summaries: %w", err)
	}
	return out, nil
}

// PurgeOlderThan implements Store. Deletes spans whose start_time is before
// cutoff and logs whose time is before cutoff; returns the combined affected
// row count.
func (p *PostgresStore) PurgeOlderThan(ctx context.Context, cutoff time.Time) (int, error) {
	cutoffNs := cutoff.UnixNano()
	r1, err := p.db.ExecContext(ctx,
		`DELETE FROM otel_spans WHERE start_time_unix_nano < $1`, cutoffNs)
	if err != nil {
		return 0, fmt.Errorf("otelstore: purge spans: %w", err)
	}
	r2, err := p.db.ExecContext(ctx,
		`DELETE FROM otel_logs WHERE time_unix_nano < $1`, cutoffNs)
	if err != nil {
		return 0, fmt.Errorf("otelstore: purge logs: %w", err)
	}
	n1, _ := r1.RowsAffected()
	n2, _ := r2.RowsAffected()
	return int(n1 + n2), nil
}

// encodeAttrs serialises an attribute map as compact JSON. nil maps round-trip
// to the empty object so the JSONB column never carries SQL NULL.
func encodeAttrs(m map[string]string) ([]byte, error) {
	if len(m) == 0 {
		return []byte(`{}`), nil
	}
	// Sort keys so the column value is stable — easier to eyeball in psql.
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	ordered := make(map[string]string, len(m))
	for _, k := range keys {
		ordered[k] = m[k]
	}
	b, err := json.Marshal(ordered)
	if err != nil {
		return nil, fmt.Errorf("otelstore: encode attrs: %w", err)
	}
	return b, nil
}

// decodeAttrs is the inverse of encodeAttrs. Failure to decode is treated as
// "no attributes" rather than a hard error — the column may have been written
// by an older schema and we would rather render a half-broken trace than 500.
func decodeAttrs(b []byte) map[string]string {
	if len(b) == 0 {
		return nil
	}
	var m map[string]string
	if err := json.Unmarshal(b, &m); err != nil {
		return nil
	}
	return m
}
