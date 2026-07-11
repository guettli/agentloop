package webui

import (
	"net/http"
	"os"
)

// The three probe endpoints, and the reason they are not the same handler.
//
// Liveness answers "is this process wedged, should Kubernetes kill it". It
// must therefore depend on NOTHING external. If liveness pinged ClickHouse or
// the config DB, an outage in either would fail the probe, Kubernetes would
// restart the daemon, the dependency would still be down, and the daemon would
// crashloop — turning someone else's outage into ours while destroying the
// in-flight tick and the adopted worker Jobs. So livez is deliberately trivial:
// if the mux can answer, the process is alive.
//
// Readiness answers "can this replica serve traffic, should it stay in the
// Service endpoints". That one does check dependencies — but only the ones the
// daemon genuinely cannot serve without.
//
// ClickHouse is checked by NEITHER. It backs the CI trace viewer, which is a
// nice-to-have: with it down the daemon still receives webhooks, still runs
// ticks, still dispatches agents. Failing readiness on it would pull the
// webhook receiver out of the Service and silently stop deliveries over a
// broken trace page. The viewer returns its own 503 instead.

// handleLivez reports that the process is running and the mux is answering.
// It checks nothing else, on purpose — see the comment above.
func (s *Server) handleLivez(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok\n"))
}

// handleReadyz reports whether this replica can serve traffic.
//
// It probes the two stores the daemon cannot work without: the config DB (a
// real query, not just a non-nil check — a corrupt or unreadable SQLite file
// is exactly the failure a readiness probe exists to catch) and the passkey
// store's directory, without which nobody can authenticate to the Web UI.
func (s *Server) handleReadyz(w http.ResponseWriter, _ *http.Request) {
	if s.cfg.ConfigDB != nil {
		if _, err := s.cfg.ConfigDB.SchemaVersion(); err != nil {
			http.Error(w, "config db unavailable: "+err.Error(), http.StatusServiceUnavailable)
			return
		}
	}

	if s.cfg.Store != nil {
		if _, err := os.Stat(s.cfg.Store.Dir()); err != nil {
			http.Error(w, "passkey store unavailable: "+err.Error(), http.StatusServiceUnavailable)
			return
		}
	}

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok\n"))
}
