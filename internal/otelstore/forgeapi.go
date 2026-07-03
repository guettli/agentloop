package otelstore

import (
	"context"
	"fmt"
	"time"
)

// forgeAPICallsMetric is the Prometheus counter the daemon exposes for every
// forge HTTP call (mirrors internal/metrics.forgeAPICallsMetric). Queries
// filter on this name so unrelated metrics scraped from the same /metrics
// endpoint do not pollute the ranking.
const forgeAPICallsMetric = "agentloop_forge_api_requests_total"

// forgeAPISumTable is the table the OTel Collector's clickhouseexporter writes
// counter samples to under its default naming. The daemon queries it read-only;
// the exporter owns schema creation.
const forgeAPISumTable = "otel_metrics_sum"

// ForgeAPIUsage implements ForgeAPIUsageStore against ClickHouse. The query
// derives the per-series call delta over the window (max − min of the
// monotonic counter) so a daemon restart mid-window only zeroes that series'
// contribution rather than skewing the whole ranking negative. The per-series
// deltas are then summed by the group-by label.
func (c *ClickHouseStore) ForgeAPIUsage(ctx context.Context, window time.Duration, groupBy ForgeAPIUsageGroupBy, limit int) ([]ForgeAPIUsageRow, error) {
	if window <= 0 {
		window = 24 * time.Hour
	}
	if limit <= 0 {
		limit = 20
	}
	col, ok := forgeAPIGroupByColumn(groupBy)
	if !ok {
		return nil, fmt.Errorf("otelstore: unknown group-by %q", groupBy)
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

	rows, err := c.db.QueryContext(ctx, q, forgeAPICallsMetric, int64(window/time.Second), int64(limit))
	if err != nil {
		return nil, fmt.Errorf("otelstore: query forge api usage: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]ForgeAPIUsageRow, 0, limit)
	for rows.Next() {
		var r ForgeAPIUsageRow
		if err := rows.Scan(&r.Key, &r.Calls); err != nil {
			return nil, fmt.Errorf("otelstore: scan forge api usage row: %w", err)
		}
		if r.Calls <= 0 {
			continue
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("otelstore: iter forge api usage: %w", err)
	}
	return out, nil
}

// forgeAPIGroupByColumn maps a ForgeAPIUsageGroupBy onto the ClickHouse
// expression that picks the matching label out of the metric's Attributes
// map. Returns false for unknown values so the handler can 400 instead of
// silently returning a garbage query.
func forgeAPIGroupByColumn(g ForgeAPIUsageGroupBy) (string, bool) {
	switch g {
	case ForgeAPIUsageGroupByOp:
		return "attrs['op']", true
	case ForgeAPIUsageGroupByRoute:
		return "attrs['route']", true
	case ForgeAPIUsageGroupByRepo:
		return "attrs['repo']", true
	case ForgeAPIUsageGroupByLoop:
		return "attrs['loop']", true
	}
	return "", false
}

// Compile-time check that ClickHouseStore satisfies ForgeAPIUsageStore.
var _ ForgeAPIUsageStore = (*ClickHouseStore)(nil)
