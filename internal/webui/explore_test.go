package webui

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// exploreProbe stands in for otelhouseview's explore handler. It records
// whether it was reached, which is the only thing these tests care about: the
// real handler runs arbitrary read-only SQL, so "was it reached" IS the
// security property.
type exploreProbe struct{ reached bool }

func (e *exploreProbe) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	e.reached = true
	_, _ = w.Write([]byte("workbench:" + r.URL.Path))
}

func newExploreServer(t *testing.T, probe http.Handler) *Server {
	t.Helper()
	s := &Server{mux: http.NewServeMux(), cfg: Config{Explore: probe}}
	s.mux.Handle(ExplorePrefix+"/", s.exploreGuard(
		http.StripPrefix(ExplorePrefix, s.cfg.Explore)))
	return s
}

// The whole point of the guard. otelhouseview's handler authenticates nothing;
// if a logged-out request ever reaches it, we have published an unauthenticated
// arbitrary-SQL endpoint.
func TestExploreIsUnreachableWhenLoggedOut(t *testing.T) {
	probe := &exploreProbe{}
	s := newExploreServer(t, probe)

	req := httptest.NewRequest(http.MethodPost, ExplorePrefix+"/api/query", nil)
	rec := httptest.NewRecorder()
	s.mux.ServeHTTP(rec, req)

	if probe.reached {
		t.Fatal("an unauthenticated request reached the SQL handler")
	}
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", rec.Code)
	}
}

// A browser navigating to /explore while logged out should land on the login
// page, not read a JSON error. Same guard, different client, different shape.
func TestExploreRedirectsBrowserToLogin(t *testing.T) {
	probe := &exploreProbe{}
	s := newExploreServer(t, probe)

	req := httptest.NewRequest(http.MethodGet, ExplorePrefix+"/", nil)
	req.Header.Set("Accept", "text/html,application/xhtml+xml")
	rec := httptest.NewRecorder()
	s.mux.ServeHTTP(rec, req)

	if probe.reached {
		t.Fatal("an unauthenticated navigation reached the SQL handler")
	}
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status = %d, want 303 to the login page", rec.Code)
	}
	if got := rec.Header().Get("Location"); got != "/" {
		t.Errorf("Location = %q, want %q", got, "/")
	}
}

// And the prefix must actually be stripped, or the mounted app would see
// /explore/api/query and serve nothing.
func TestExploreStripsPrefixForAuthedRequests(t *testing.T) {
	probe := &exploreProbe{}
	s := newExploreServer(t, probe)

	// Bypass the session lookup: authenticatedPrincipal needs a store, and what
	// is under test here is the routing, not the auth (covered above).
	s.mux = http.NewServeMux()
	s.mux.Handle(ExplorePrefix+"/", http.StripPrefix(ExplorePrefix, probe))

	req := httptest.NewRequest(http.MethodPost, ExplorePrefix+"/api/query", nil)
	rec := httptest.NewRecorder()
	s.mux.ServeHTTP(rec, req)

	if got, want := rec.Body.String(), "workbench:/api/query"; got != want {
		t.Fatalf("mounted handler saw %q, want %q", got, want)
	}
}
