package webui

import (
	"net/http"
	"time"
)

// The Claude agent (acpx / Claude Code) hits Anthropic's per-account quota
// intermittently: the API returns a "You've hit your limit · resets <H>(:MM)
// (am|pm) (UTC)" error and every run parked against that account fails until
// the reset. The loop runner detects this (see rateLimitWait /
// setCooldown in internal/loop) and writes a per-loop cooldown.json so the
// tick engine skips the loop until the quota resets. The event is otherwise
// only visible via the per-issue "hit the Anthropic API rate limit" comment,
// which an operator has to be watching the right issue to notice.
//
// This endpoint surfaces the daemon-wide state so the SPA can render a global
// banner at the top of the UI, mirroring the reconnect banner's placement —
// see issue #909.

// agentQuotaStatus is the JSON body returned by GET /api/v1/agent-quota. It is
// derived from Data.QuotaHeldLoops, so the same "cooldown.json with a non-auth
// reason and a still-future until" rule that gates the tick engine drives the
// banner.
type agentQuotaStatus struct {
	// Active is true when at least one loop is parked in a rate-limit
	// cooldown that has not yet lapsed. The SPA's banner keys off this
	// single flag so callers don't have to inspect the loops list.
	Active bool `json:"active"`

	// SoonestLimitedUntil is the earliest Until across the parked loops —
	// the moment the daemon will resume the next of them. RFC3339 UTC,
	// omitted when Active is false so an "in Xh Ym" countdown has nothing
	// to render against.
	SoonestLimitedUntil string `json:"soonestLimitedUntil,omitempty"`

	// Scope classifies the soonest-resuming loop's Anthropic quota —
	// "weekly" for the multi-day cap, empty for the hourly / extra-usage
	// limit. The banner keys its heading off this so a week-long park reads
	// differently from a short hourly cooldown (issue #1145).
	Scope string `json:"scope,omitempty"`

	// Message is the soonest-resuming loop's original Anthropic quota error
	// text (account suffix stripped), shown verbatim in the banner so an
	// operator sees exactly what Claude reported (issue #1145).
	Message string `json:"message,omitempty"`

	// Loops carries per-loop detail so the banner can name the affected
	// loops. Sorted by (Until asc, Name asc) so the earliest resume comes
	// first and the order is stable across polls. Empty when Active is false.
	Loops []agentQuotaLoop `json:"loops,omitempty"`
}

// agentQuotaLoop names one parked loop and when the daemon will retry it.
type agentQuotaLoop struct {
	Name         string `json:"name"`
	LimitedUntil string `json:"limitedUntil"`
	// Scope and Message mirror the cooldown that parked this loop so the
	// banner can render per-loop detail (issue #1145).
	Scope   string `json:"scope,omitempty"`
	Message string `json:"message,omitempty"`
}

// handleAgentQuotaStatus (GET /api/v1/agent-quota) reports the loops parked in
// an Anthropic-quota rate-limit cooldown so the SPA can render a global banner
// (issue #909). Authenticated per-handler (operator only) — the daemon-wide
// quota state is not something anonymous callers should be able to poll.
func (s *Server) handleAgentQuotaStatus(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authenticatedPrincipal(r); !ok {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	out := agentQuotaStatus{}
	if s.cfg.Data == nil {
		writeJSON(w, http.StatusOK, out)
		return
	}
	held := s.cfg.Data.QuotaHeldLoops(s.now())
	if len(held) == 0 {
		writeJSON(w, http.StatusOK, out)
		return
	}
	// QuotaHeldLoops sorts by (Until asc, Name asc), so held[0] is the
	// soonest resume — exactly what the banner countdown ticks against.
	out.Active = true
	out.SoonestLimitedUntil = held[0].Until.UTC().Format(time.RFC3339)
	// The soonest-resuming loop drives the banner heading and echoed message
	// — it is the one an operator is waiting on first.
	out.Scope = held[0].Scope
	out.Message = held[0].Message
	out.Loops = make([]agentQuotaLoop, 0, len(held))
	for _, h := range held {
		out.Loops = append(out.Loops, agentQuotaLoop{
			Name:         h.Name,
			LimitedUntil: h.Until.UTC().Format(time.RFC3339),
			Scope:        h.Scope,
			Message:      h.Message,
		})
	}
	writeJSON(w, http.StatusOK, out)
}
