package webui

import (
	"errors"
	"net/http"

	"github.com/guettli/otelhouseview/ciview"
	"github.com/guettli/otelhouseview/otelstore"
)

// ciIndexLimit caps the number of runs listed at /ci/. Large enough to fit a
// week of dense CI activity, small enough that the page renders cheaply on
// every request (the viewer is not paginated yet).
const ciIndexLimit = 200

// handleCIIndex renders the list of recent CI runs read back from otelhouse's
// shared ClickHouse — where the otelhouse gateway landed the spans agentloop
// and Dagger exported over OTLP. cfg.OTelStore is mandatory (validated in New),
// so this route is always registered.
func (s *Server) handleCIIndex(w http.ResponseWriter, r *http.Request) {
	summaries, err := s.cfg.OTelStore.ListTraces(r.Context(), ciIndexLimit)
	if err != nil {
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
	traceID := r.PathValue("traceID")
	if traceID == "" {
		http.NotFound(w, r)
		return
	}
	trace, err := s.cfg.OTelStore.GetTrace(r.Context(), traceID)
	if err != nil {
		if errors.Is(err, otelstore.ErrNotFound) {
			http.NotFound(w, r)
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
