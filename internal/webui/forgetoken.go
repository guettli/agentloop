package webui

import (
	"net/http"
	"net/url"
	"sort"
	"time"

	"github.com/guettli/agentloop/internal/auth"
)

// The daemon authenticates every loop's forge calls with one shared PAT
// (GITHUB_TOKEN). When it expires or is revoked, every loop 401s at once and
// the only prior evidence was one ERROR line per repo per --interval in a log
// nobody tails — the tick counter just stopped moving (issue #973).
//
// This endpoint surfaces the daemon-wide forge-token health so the SPA can
// render a global banner, mirroring the Claude reconnect banner (issue #966):
// an action-required banner once calls come back 401, and a low-severity
// heads-up while the token is still valid but within a week of expiry. The
// expiry comes from the github-authentication-token-expiration header the
// forge returns on any authenticated REST call, captured by the loop preflight
// (see internal/loop noteForgeAuthOK), so "expires in N days" needs no extra
// endpoint.

// forgeTokenExpiringSoonWindow is how far ahead of the PAT's expiry the status
// endpoint starts flagging it as "expiring soon" so the SPA renders a
// soft-warning banner. Matches the Claude token window (issue #966): a week is
// enough for the operator to rotate the token at a convenient time rather than
// waking up to a stalled queue.
const forgeTokenExpiringSoonWindow = 7 * 24 * time.Hour

// forgeAuthStatus is the JSON body returned by GET /api/v1/forge-auth. It is
// derived from the daemon-wide forgetoken.Tracker the loop preflight feeds, so
// the same 401/expiry the tick engine observes drives the banner.
type forgeAuthStatus struct {
	// Unauthorized is true when at least one loop's forge calls are currently
	// coming back 401 — the shared token is invalid, revoked or expired. The
	// SPA's action-required banner keys off this single flag.
	Unauthorized bool `json:"unauthorized"`

	// UnauthorizedLoops names the affected loops, for the banner's detail
	// line. Sorted by loop name, empty when Unauthorized is false.
	UnauthorizedLoops []string `json:"unauthorizedLoops,omitempty"`

	// ExpiresAt is the soonest token expiry across loops, RFC3339 UTC, when the
	// forge reported one. Omitted when unknown (non-expiring token or a
	// non-GitHub backend).
	ExpiresAt string `json:"expiresAt,omitempty"`

	// ExpiringSoon is true when the token has not yet expired but its expiry
	// falls inside forgeTokenExpiringSoonWindow. Drives the low-severity
	// heads-up banner (issue #973).
	ExpiringSoon bool `json:"expiringSoon"`

	// DaysUntilExpiry is the whole number of days until the soonest expiry,
	// rounded down. Only set when ExpiringSoon is true, so a healthy token
	// (weeks away) does not clutter the banner with a running countdown.
	DaysUntilExpiry int `json:"daysUntilExpiry,omitempty"`

	// TokenSources names where the daemon reads the shared token for the
	// loops' forges (e.g. ["GITHUB_TOKEN"]), sorted, so the banner says which
	// credential to rotate instead of a vague "the forge token".
	TokenSources []string `json:"tokenSources,omitempty"`

	// Personal is the caller's own connected forge PAT, which the Web UI's
	// actions (comments, labels, new issues) run as. Omitted when the caller
	// has no connected identity.
	Personal *personalForgeAuthStatus `json:"personal,omitempty"`
}

// handleForgeAuthStatus (GET /api/v1/forge-auth) reports the forge-token health
// so the SPA can show the "token unauthorized / expiring soon" banner (issue
// #973). Authenticated per-handler (operator only) — the daemon-wide token
// state is not something anonymous callers should be able to poll.
func (s *Server) handleForgeAuthStatus(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authenticatedPrincipal(r); !ok {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	out := forgeAuthStatus{Personal: s.personalForgeAuth(r)}
	if s.cfg.ForgeAuth == nil {
		writeJSON(w, http.StatusOK, out)
		return
	}
	now := s.now()
	var soonest time.Time
	sources := map[string]bool{}
	for _, st := range s.cfg.ForgeAuth.Snapshot() {
		if u, err := url.Parse(st.Repo); err == nil && u.Host != "" {
			if src := auth.TokenSourceForDomain(u.Host); src != "" {
				sources[src] = true
			}
		}
		if st.Unauthorized {
			out.Unauthorized = true
			out.UnauthorizedLoops = append(out.UnauthorizedLoops, st.Loop)
		}
		// Track the soonest expiry across loops so the banner warns as soon as
		// the closest-to-expiring token enters the window.
		if !st.ExpiresAt.IsZero() && (soonest.IsZero() || st.ExpiresAt.Before(soonest)) {
			soonest = st.ExpiresAt
		}
	}
	for src := range sources {
		out.TokenSources = append(out.TokenSources, src)
	}
	sort.Strings(out.TokenSources)
	if !soonest.IsZero() {
		out.ExpiresAt = soonest.UTC().Format(time.RFC3339)
		if soonest.After(now) {
			if remaining := soonest.Sub(now); remaining < forgeTokenExpiringSoonWindow {
				out.ExpiringSoon = true
				out.DaysUntilExpiry = int(remaining / (24 * time.Hour))
			}
		}
	}
	writeJSON(w, http.StatusOK, out)
}
