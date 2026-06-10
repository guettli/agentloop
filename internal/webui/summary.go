package webui

import (
	"encoding/json"
	"net/http"
	"os"
	"sort"
	"time"
)

// SummaryAPI is the JSON shape returned by GET /api/v1/summary. It is the
// machine-readable counterpart to the dashboard's summary strip, served by
// the leader so an out-of-cluster CLI (`agentloop cluster-status`) can render
// the same numbers without on-disk access.
//
// The shape is deliberately small: the consumer renders a table, so anything
// the CLI doesn't display (per-issue runs, transcripts, …) lives elsewhere
// (the per-issue HTML/JSON endpoints once the SPA lands in #254).
type SummaryAPI struct {
	// Now is the leader's clock at the moment the summary was built, so the
	// caller can format relative "in <duration>" strings without trusting its
	// own clock (operator laptops drift).
	Now time.Time `json:"now"`

	// Leader identifies the Pod that produced this response. The CLI prints it
	// next to the numbers so an operator knows which replica answered.
	Leader LeaderInfo `json:"leader"`

	// GlobalLock is the legacy on-disk lock state. Always zero in the
	// Kubernetes deployment (the Lease is authoritative there); kept in the
	// payload for parity with the in-pod `agentloop status` inspector.
	GlobalLock GlobalLockView `json:"globalLock"`

	// Totals is the aggregated SummaryView across every loop.
	Totals SummaryView `json:"totals"`

	// Loops is one entry per configured loop, sorted by name for stable
	// output. A loop with a broken config still produces an entry (with
	// zeroed counts) so the operator can tell "missing" from "broken".
	Loops []LoopSummary `json:"loops"`
}

// LeaderInfo names the responding Pod. Both fields are best-effort; the CLI
// only uses them for display.
type LeaderInfo struct {
	Identity  string `json:"identity,omitempty"`
	Namespace string `json:"namespace,omitempty"`
}

// LoopSummary is the per-loop slice of SummaryAPI.
type LoopSummary struct {
	Name     string       `json:"name"`
	RepoURL  string       `json:"repoURL,omitempty"`
	Summary  SummaryView  `json:"summary"`
	Badge    LoopBadge    `json:"badge"`
	Cooldown CooldownView `json:"cooldown"`
}

// handleSummary returns the SummaryAPI for the running daemon. It is read-only
// and intentionally unauthenticated at the HTTP layer: the leader is reached
// via the API server's pod-proxy subresource, which already requires cluster
// RBAC, so adding a second auth layer here would just duplicate the gate.
// Composes with the API tokens from #258 when they land.
func (s *Server) handleSummary(w http.ResponseWriter, r *http.Request) {
	out, err := s.buildSummary(s.now())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

// buildSummary assembles the SummaryAPI by reusing the existing dashboard
// computation (Data.Summaries, Data.Cooldown). Splitting it out keeps the
// handler thin and gives tests a non-HTTP entry point.
func (s *Server) buildSummary(now time.Time) (SummaryAPI, error) {
	out := SummaryAPI{
		Now:    now.UTC(),
		Leader: leaderIdentity(),
	}
	lock, err := s.cfg.Data.GlobalLock()
	if err != nil {
		return SummaryAPI{}, err
	}
	out.GlobalLock = lock

	loops, err := s.cfg.Data.Loops()
	if err != nil {
		return SummaryAPI{}, err
	}
	perLoop, totals, err := s.cfg.Data.Summaries(now)
	if err != nil {
		return SummaryAPI{}, err
	}
	out.Totals = totals

	out.Loops = make([]LoopSummary, 0, len(loops))
	for _, lv := range loops {
		sum := perLoop[lv.Name]
		cd, err := s.cfg.Data.Cooldown(lv.Name)
		if err != nil {
			return SummaryAPI{}, err
		}
		out.Loops = append(out.Loops, LoopSummary{
			Name:     lv.Name,
			RepoURL:  lv.RepoURL,
			Summary:  sum,
			Badge:    sum.Badge(now),
			Cooldown: cd,
		})
	}
	sort.Slice(out.Loops, func(i, j int) bool { return out.Loops[i].Name < out.Loops[j].Name })
	return out, nil
}

// leaderIdentity returns the Pod name (from POD_NAME, downward-API wired by
// the recommended manifest) with the hostname as fallback. Mirrors
// scheduler.podIdentity so the same value appears in the lease and in this
// payload.
func leaderIdentity() LeaderInfo {
	id := os.Getenv("POD_NAME")
	if id == "" {
		if h, err := os.Hostname(); err == nil {
			id = h
		}
	}
	return LeaderInfo{Identity: id, Namespace: os.Getenv("POD_NAMESPACE")}
}
