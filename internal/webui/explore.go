package webui

import (
	"net/http"
	"strings"
)

// ExplorePrefix is where the otelhouseview query workbench is mounted.
const ExplorePrefix = "/explore"

// sessionGuard wraps a handler in agentloop's own session authentication.
//
// Two surfaces ride this guard, for related reasons. The otelhouseview explore
// workbench authenticates nothing, by construction — it is a handler that runs
// arbitrary read-only SQL, and it expects its host to decide who may reach it.
// Mounting it without this wrapper would put an unauthenticated SQL endpoint on
// the internet, so the two are deliberately registered together and never
// separately. The /ci/... viewer (issue #1066) is the second: it renders
// private-repo CI metadata (ci.repo, ci.branch, ci.commit, span names) and the
// per-span log records emitted under each run, none of which should be
// world-readable, so it rides the same guard rather than sitting outside every
// other data-rendering route.
//
// Tenancy is NOT enforced here, and must not be: the boundary is the ClickHouse
// identity in the DSN. Each tenant's daemon holds its own <ns>_ro user; row
// policies may pin it to that tenant's rows or it may see all of them (see
// openExplore), and its server-side settings profile caps what a query may
// cost. A predicate added in Go would look like a security boundary without
// being one.
//
// The 401 shape differs by client on purpose. A guarded surface is two things
// behind one prefix: an HTML app a human loads in a browser, and JSON fetches
// that app makes. A browser hitting /explore or /ci while logged out should
// land on the login page, not read a JSON error; the SPA's own fetches want the
// 401 so they can react to an expired session.
func (s *Server) sessionGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.authenticatedPrincipal(r); ok {
			next.ServeHTTP(w, r)
			return
		}
		if wantsHTML(r) {
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
	})
}

// wantsHTML reports whether this looks like a browser navigation rather than a
// fetch from the already-loaded app. Accept is the honest signal: browsers send
// text/html for a top-level navigation, and fetch() does not unless asked to.
func wantsHTML(r *http.Request) bool {
	return strings.Contains(r.Header.Get("Accept"), "text/html")
}
