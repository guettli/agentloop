package forgeusage

import (
	"context"
	"fmt"
	"time"

	"github.com/guettli/otelhouseview/otelstore"
)

// forgeAPICallsMetric is the counter the daemon records for every forge HTTP
// call (mirrors internal/metrics.forgeAPICallsMetric). Queries filter on this
// name so the other meters the daemon exports over the same OTLP stream do not
// pollute the ranking.
const forgeAPICallsMetric = "agentloop_forge_api_requests_total"

// forgeAPISumTable is the table the gateway's clickhouseexporter writes counter
// samples to under its default naming. The daemon queries it read-only (as
// agentloop_ro, behind the tenant row policies); the exporter owns schema
// creation.
const forgeAPISumTable = "otel_metrics_sum"

// ClickHouse implements Store on top of the shared read layer's ClickHouseStore,
// running agentloop's own query against otel_metrics_sum over that store's
// connection handle. The embedded store keeps ClickHouse usable wherever an
// otelstore.Store is expected, so one value can back both the CI viewer and the
// usage panel.
type ClickHouse struct {
	*otelstore.ClickHouseStore
}

// ForgeAPIUsage implements Store against ClickHouse. The query derives the
// per-series call delta over the window (max − min of the monotonic counter)
// so a daemon restart mid-window only zeroes that series' contribution rather
// than skewing the whole ranking negative. The per-series deltas are then
// summed by the group-by label.
func (c ClickHouse) ForgeAPIUsage(ctx context.Context, window time.Duration, groupBy GroupBy, limit int) ([]Row, error) {
	if window <= 0 {
		window = 24 * time.Hour
	}
	if limit <= 0 {
		limit = 20
	}
	col, ok := groupByColumn(groupBy)
	if !ok {
		return nil, fmt.Errorf("forgeusage: unknown group-by %q", groupBy)
	}

	// The inner query computes one delta per unique series (a series is a
	// unique combination of the metric-level Attributes map). The outer query
	// re-aggregates those deltas by the requested label. Casting the interval
	// to seconds keeps the DSN agnostic to ClickHouse's INTERVAL literal
	// syntax which varies by client version.
	q := fmt.Sprintf(`
SELECT %s AS key, toInt64(sum(delta)) AS calls
FROM (
    SELECT Attributes AS attrs, max(Value) - min(Value) AS delta
    FROM %s
    WHERE MetricName = ?
      AND TimeUnix >= now() - toIntervalSecond(?)
    GROUP BY attrs
)
WHERE key != ''
GROUP BY key
ORDER BY calls DESC
LIMIT ?`, col, forgeAPISumTable)

	rows, err := c.DB().QueryContext(ctx, q, forgeAPICallsMetric, int64(window/time.Second), int64(limit))
	if err != nil {
		return nil, fmt.Errorf("forgeusage: query forge api usage: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]Row, 0, limit)
	for rows.Next() {
		var r Row
		if err := rows.Scan(&r.Key, &r.Calls); err != nil {
			return nil, fmt.Errorf("forgeusage: scan forge api usage row: %w", err)
		}
		if r.Calls <= 0 {
			continue
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("forgeusage: iter forge api usage: %w", err)
	}
	return out, nil
}

// groupByColumn maps a GroupBy onto the ClickHouse expression that picks the
// matching label out of the metric's Attributes map. Returns false for unknown
// values so the handler can 400 instead of silently returning a garbage query.
func groupByColumn(g GroupBy) (string, bool) {
	switch g {
	case GroupByOp:
		return "attrs['op']", true
	case GroupByRoute:
		return "attrs['route']", true
	case GroupByRepo:
		return "attrs['repo']", true
	case GroupByLoop:
		return "attrs['loop']", true
	}
	return "", false
}

// Compile-time check that ClickHouse satisfies both read surfaces.
var (
	_ Store           = ClickHouse{}
	_ otelstore.Store = ClickHouse{}
)
