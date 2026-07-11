// Package forgeusage ranks agentloop's forge API callers by observed call
// volume, reading back the counter samples the daemon itself pushed over OTLP
// to the otelhouse gateway, which wrote them into the shared ClickHouse
// (issue #645). Nothing scrapes the daemon: the meter behind /metrics is the
// same one the OTLP reader exports.
//
// It is agentloop-specific and therefore lives here rather than in the shared
// github.com/guettli/otelhouseview read layer: the metric name, the label set
// and the group-by dimensions are all agentloop's. ClickHouse reuses the
// library store's connection via its DB() handle so both read paths share one
// pool and one tenancy boundary (the DSN's ClickHouse identity).
package forgeusage

import (
	"context"
	"time"
)

// Row is one row of the "top X by forge call volume" table rendered on the
// Web UI's forge API usage panel (issue #645). Calls is the observed delta of
// `agentloop_forge_api_requests_total` over the query window, summed across
// every series that shares the group-by key.
type Row struct {
	Key   string
	Calls int64
}

// GroupBy names one of the labels the usage panel can rank on. Kept as a
// string so the HTTP handler can forward the query param without splitting
// into an enum per dimension.
type GroupBy string

const (
	GroupByOp    GroupBy = "op"
	GroupByRoute GroupBy = "route"
	GroupByRepo  GroupBy = "repo"
	GroupByLoop  GroupBy = "loop"
)

// Store is the read surface for the ClickHouse-backed forge API usage panel
// (issue #645). Deployments without a metric store — no CLICKHOUSE_DSN to read
// back through, or no OTLP metric export writing the counters in the first
// place — leave it unset; the Web UI handler then returns 503 so the SPA can
// show a clean "not configured" state.
type Store interface {
	// ForgeAPIUsage returns the top-N rows for the last window, ranked by the
	// observed call delta of `agentloop_forge_api_requests_total`. groupBy
	// picks which label the aggregation ranks on.
	ForgeAPIUsage(ctx context.Context, window time.Duration, groupBy GroupBy, limit int) ([]Row, error)
}
