package webui

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/guettli/agentloop/internal/forgeusage"
	"github.com/guettli/agentloop/internal/webui/apiv1"
)

// forgeAPIUsageWindows maps the openapi enum onto real Go durations. Kept in
// one place so the query handler and any future SSE hooks stay in sync.
var forgeAPIUsageWindows = map[apiv1.GetForgeAPIUsageParamsWindow]time.Duration{
	apiv1.GetForgeAPIUsageParamsWindowN1h:  time.Hour,
	apiv1.GetForgeAPIUsageParamsWindowN24h: 24 * time.Hour,
	apiv1.GetForgeAPIUsageParamsWindowN7d:  7 * 24 * time.Hour,
	apiv1.GetForgeAPIUsageParamsWindowN30d: 30 * 24 * time.Hour,
}

// forgeUsageQueryTimeout bounds the metric-store query behind GetForgeAPIUsage
// so a slow or unreachable VictoriaMetrics fails fast instead of stalling the
// response (issue #1018).
//
// It is a var, not a const, only so tests can shrink it; nothing at runtime
// reassigns it.
var forgeUsageQueryTimeout = 5 * time.Second

// GetForgeAPIUsage returns the VictoriaMetrics-backed ranking of forge API callers
// over a query window (issue #645). Deployments without a metric store 503 so
// the SPA can render a clean "not configured" state.
func (h *apiHandler) GetForgeAPIUsage(w http.ResponseWriter, r *http.Request, params apiv1.GetForgeAPIUsageParams) {
	usageStore := h.s.cfg.ForgeUsage
	if usageStore == nil {
		writeJSONErrorCode(w, http.StatusServiceUnavailable,
			"forge API usage requires VICTORIAMETRICS_URL (to read the metrics back) and OTLP metric export configured (to write them)",
			"usage-store-not-configured")
		return
	}

	window := 24 * time.Hour
	if params.Window != nil {
		if d, ok := forgeAPIUsageWindows[*params.Window]; ok {
			window = d
		}
	}
	groupBy := forgeusage.GroupByOp
	if params.GroupBy != nil {
		groupBy = forgeusage.GroupBy(*params.GroupBy)
	}
	limit := 20
	if params.Limit != nil {
		limit = int(*params.Limit)
	}

	ctx, cancel := context.WithTimeout(r.Context(), forgeUsageQueryTimeout)
	defer cancel()
	rows, err := usageStore.ForgeAPIUsage(ctx, window, groupBy, limit)
	if err != nil {
		// A slow/unreachable metric store trips the deadline; surface that as a
		// distinct 504 so the SPA does not mislabel a timeout as "not
		// configured" (issue #1018).
		if errors.Is(err, context.DeadlineExceeded) {
			writeJSONErrorCode(w, http.StatusGatewayTimeout,
				"forge API usage query timed out against the metric store", "usage-store-timeout")
			return
		}
		// The query layer distinguishes "not configured yet" (no metrics
		// received) from a genuine error via the error string; either shape
		// still 503s so the SPA branches on the response code, not the
		// message body.
		writeJSONErrorCode(w, http.StatusServiceUnavailable, err.Error(), "usage-store-not-configured")
		return
	}

	out := apiv1.ForgeAPIUsageView{
		Window:  apiv1.ForgeAPIUsageViewWindow(paramWindowString(params.Window)),
		GroupBy: apiv1.ForgeAPIUsageViewGroupBy(paramGroupByString(params.GroupBy)),
		Rows:    make([]apiv1.ForgeAPICallBucket, 0, len(rows)),
	}
	for _, r := range rows {
		out.Rows = append(out.Rows, apiv1.ForgeAPICallBucket{Key: r.Key, Calls: r.Calls})
	}
	writeJSON(w, http.StatusOK, out)
}

// paramWindowString returns the string form of an optional window param,
// defaulting to "24h" when unset so the response echoes back the effective
// window regardless of whether the client set it.
func paramWindowString(p *apiv1.GetForgeAPIUsageParamsWindow) string {
	if p == nil {
		return string(apiv1.GetForgeAPIUsageParamsWindowN24h)
	}
	return string(*p)
}

// paramGroupByString returns the string form of an optional groupBy param,
// defaulting to "op" so the response echoes the effective grouping.
func paramGroupByString(p *apiv1.GetForgeAPIUsageParamsGroupBy) string {
	if p == nil {
		return string(apiv1.GetForgeAPIUsageParamsGroupByOp)
	}
	return string(*p)
}
