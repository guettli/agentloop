package webui

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/guettli/otelhouseview/ciview"
	"github.com/guettli/otelhouseview/otelstore"
)

// ciIndexLimit caps the number of runs listed at /ci/. Large enough to fit a
// week of dense CI activity, small enough that the page renders cheaply on
// every request (the viewer is not paginated yet).
const ciIndexLimit = 200

// ciIndexWindow bounds how far back the listing scans. The query is a scan of
// the shared traces table, and nothing on this page is served by rows older
// than a release cycle.
const ciIndexWindow = 30 * 24 * time.Hour

// ciAttrKeys are the resource-attribute keys that mark a trace as a CI run.
// A trace carrying any of them is listed; everything else is not.
//
// Without this filter the page was unusable: agentloop's own daemon shares
// this tenant and emits a span per forge API call, so 200 rows of listing
// covered about ten seconds of daemon traffic and not one CI run. The daemon's
// own traces are still fetchable by id at /ci/<traceID> and queryable at
// /explore — they are just not what a page titled "CI runs" is for.
//
// ci.commit is what agentloop's and any future workflow sets deliberately;
// dagger.io/git.ref is what the Dagger CLI stamps on its own, and is what
// makes sharedinbox's runs (same tenant, workflow not updated) show up here.
var ciAttrKeys = []string{"ci.commit", "dagger.io/git.ref"}

// handleCIIndex renders the list of recent CI runs read back from otelhouse's
// shared ClickHouse — where the otelhouse gateway landed the spans Dagger
// exported over OTLP.
func (s *Server) handleCIIndex(w http.ResponseWriter, r *http.Request) {
	if s.cfg.OTelStore == nil {
		http.Error(w, "CI trace viewer is unavailable (ClickHouse is disconnected)", http.StatusServiceUnavailable)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), clickHouseQueryTimeout)
	defer cancel()
	summaries, err := s.cfg.OTelStore.ListTracesFiltered(ctx, otelstore.ListOptions{
		Limit:            ciIndexLimit,
		ResourceAttrKeys: ciAttrKeys,
		Since:            time.Now().Add(-ciIndexWindow),
	})
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			http.Error(w, "list traces: ClickHouse query timed out", http.StatusGatewayTimeout)
			return
		}
		http.Error(w, "list traces: "+err.Error(), http.StatusInternalServerError)
		return
	}
	body, err := ciview.RenderIndex(summaries)
	if err != nil {
		http.Error(w, "render index: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(body)
}

// handleCITrace renders the HTML page for a single CI run identified by its
// OTLP trace id.
func (s *Server) handleCITrace(w http.ResponseWriter, r *http.Request) {
	if s.cfg.OTelStore == nil {
		http.Error(w, "CI trace viewer is unavailable (ClickHouse is disconnected)", http.StatusServiceUnavailable)
		return
	}
	traceID := r.PathValue("traceID")
	if traceID == "" {
		http.NotFound(w, r)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), clickHouseQueryTimeout)
	defer cancel()
	trace, err := s.cfg.OTelStore.GetTrace(ctx, traceID)
	if err != nil {
		if errors.Is(err, otelstore.ErrNotFound) {
			http.NotFound(w, r)
			return
		}
		if errors.Is(err, context.DeadlineExceeded) {
			http.Error(w, "get trace: ClickHouse query timed out", http.StatusGatewayTimeout)
			return
		}
		http.Error(w, "get trace: "+err.Error(), http.StatusInternalServerError)
		return
	}
	body, err := ciview.RenderTrace(trace)
	if err != nil {
		http.Error(w, "render trace: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(body)
}
