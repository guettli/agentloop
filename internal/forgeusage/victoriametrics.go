package forgeusage

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// forgeAPICallsMetric is the counter the daemon records for every forge HTTP
// call (mirrors internal/metrics.forgeAPICallsMetric). Queries filter on this
// name so the other meters the daemon exports over the same OTLP stream do not
// pollute the ranking.
const forgeAPICallsMetric = "agentloop_forge_api_requests_total"

// VictoriaMetrics implements Store by ranking the forge API counter through a
// Prometheus-compatible instant query against VictoriaMetrics.
//
// agentloop pushes its OTLP metrics to an in-cluster collector that
// remote-writes them to VictoriaMetrics, so the counter now lives there rather
// than in otelhouse's ClickHouse (which keeps only logs and traces). Only the
// metric-backed usage panel reads from here; the CI trace/log viewer still
// reads ClickHouse through otelstore.
type VictoriaMetrics struct {
	baseURL string
	http    *http.Client
}

// OpenVictoriaMetrics builds a Store against the VictoriaMetrics HTTP API at
// baseURL (e.g. http://10.0.0.10:8428). Callers pass "" through as a nil Store
// (leave ForgeUsage unset) so the Web UI handler returns 503; this constructor
// assumes a non-empty URL.
func OpenVictoriaMetrics(baseURL string) VictoriaMetrics {
	return VictoriaMetrics{
		baseURL: strings.TrimRight(baseURL, "/"),
		http:    &http.Client{Timeout: 15 * time.Second},
	}
}

// promLabel maps a GroupBy onto the VictoriaMetrics label the OTLP metric
// attribute became after prometheusremotewrite conversion (a 1:1 name mapping).
// Returns false for unknown values so the handler can 400 instead of building a
// garbage query.
func promLabel(g GroupBy) (string, bool) {
	switch g {
	case GroupByOp, GroupByRoute, GroupByRepo, GroupByLoop:
		return string(g), true
	}
	return "", false
}

// ForgeAPIUsage runs topk(limit, sum by (<label>) (increase(metric[window])))
// as an instant query. increase() derives the per-series counter delta over the
// window and is counter-reset aware, so a daemon restart mid-window only zeroes
// that series' contribution rather than skewing the ranking negative -- the
// same intent as the ClickHouse max-min query this replaced. The {label!=""}
// matcher reproduces that query's filter dropping the empty key.
func (v VictoriaMetrics) ForgeAPIUsage(ctx context.Context, window time.Duration, groupBy GroupBy, limit int) ([]Row, error) {
	if window <= 0 {
		window = 24 * time.Hour
	}
	if limit <= 0 {
		limit = 20
	}
	label, ok := promLabel(groupBy)
	if !ok {
		return nil, fmt.Errorf("forgeusage: unknown group-by %q", groupBy)
	}

	q := fmt.Sprintf(`topk(%d, sum by (%s) (increase(%s{%s!=""}[%ds])))`,
		limit, label, forgeAPICallsMetric, label, int64(window/time.Second))

	endpoint := v.baseURL + "/api/v1/query?" + url.Values{"query": {q}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("forgeusage: build query: %w", err)
	}
	resp, err := v.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("forgeusage: query victoriametrics: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("forgeusage: victoriametrics returned %s", resp.Status)
	}

	var body struct {
		Status string `json:"status"`
		Data   struct {
			Result []struct {
				Metric map[string]string `json:"metric"`
				Value  [2]any            `json:"value"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, fmt.Errorf("forgeusage: decode victoriametrics response: %w", err)
	}
	if body.Status != "success" {
		return nil, fmt.Errorf("forgeusage: victoriametrics query status %q", body.Status)
	}

	out := make([]Row, 0, len(body.Data.Result))
	for _, r := range body.Data.Result {
		key := r.Metric[label]
		if key == "" {
			continue
		}
		// An instant-vector sample value is [<timestamp float>, "<number>"].
		s, ok := r.Value[1].(string)
		if !ok {
			return nil, fmt.Errorf("forgeusage: unexpected value type %T", r.Value[1])
		}
		f, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return nil, fmt.Errorf("forgeusage: parse value %q: %w", s, err)
		}
		calls := int64(f)
		if calls <= 0 {
			continue
		}
		out = append(out, Row{Key: key, Calls: calls})
	}
	// topk ranks server-side, but the result order is not guaranteed; sort to
	// honour the "ORDER BY calls DESC" contract the panel relied on.
	sort.SliceStable(out, func(i, j int) bool { return out[i].Calls > out[j].Calls })
	return out, nil
}

// Compile-time check that VictoriaMetrics satisfies the read surface.
var _ Store = VictoriaMetrics{}
