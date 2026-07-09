package webui

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/fstest"

	"github.com/guettli/agentloop/internal/otelstore"
	"github.com/guettli/agentloop/internal/webui/store"
)

func newSPAServer(t *testing.T, spaFS *fstest.MapFS) *Server {
	t.Helper()
	cfg := Config{
		RPID:      "localhost",
		Origins:   []string{"http://localhost"},
		Data:      NewData(storeFromDir(t, t.TempDir()), t.TempDir()),
		Store:     store.New(t.TempDir()),
		OTelStore: otelstore.NewMemoryStore(),
	}
	if spaFS != nil {
		cfg.SPA = spaFS
	}
	s, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s
}

func get(t *testing.T, s *Server, path string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, path, nil)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}

func TestSPAServesIndexAndAssets(t *testing.T) {
	spaFS := &fstest.MapFS{
		"index.html":           {Data: []byte("<!doctype html><div id=app></div>")},
		"assets/index-abc.js":  {Data: []byte("console.log(1)")},
		"assets/index-abc.css": {Data: []byte("body{}")},
	}
	s := newSPAServer(t, spaFS)

	// Root serves index.html with no-cache.
	w := get(t, s, "/")
	if w.Code != http.StatusOK {
		t.Fatalf("GET / status %d, body=%s", w.Code, w.Body.String())
	}
	if ct := w.Header().Get("Content-Type"); ct != "text/html; charset=utf-8" {
		t.Errorf("content-type = %q", ct)
	}
	if w.Header().Get("Cache-Control") != "no-cache" {
		t.Errorf("index should be no-cache, got %q", w.Header().Get("Cache-Control"))
	}
	if w.Body.String() == "" {
		t.Error("empty index body")
	}

	// Assets are served from the embedded FS.
	wa := get(t, s, "/assets/index-abc.js")
	if wa.Code != http.StatusOK || wa.Body.String() != "console.log(1)" {
		t.Fatalf("GET asset status %d body=%q", wa.Code, wa.Body.String())
	}
}

func TestSPADisabledLeavesRootUnrouted(t *testing.T) {
	s := newSPAServer(t, nil) // no SPA
	w := get(t, s, "/")
	if w.Code != http.StatusNotFound {
		t.Fatalf("GET / status %d, want 404 when SPA disabled", w.Code)
	}
}

func TestSPADoesNotShadowAPI(t *testing.T) {
	// With the SPA mounted, the API still wins: an unauthenticated API call
	// returns the JSON 401, not the SPA index.
	spaFS := &fstest.MapFS{"index.html": {Data: []byte("<html></html>")}}
	s := newSPAServer(t, spaFS)
	w := get(t, s, "/api/v1/dashboard")
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("GET /api/v1/dashboard status %d, want 401 — body=%s", w.Code, w.Body.String())
	}
}

// TestSPAServesDeepLinks covers issue #510: with History API routing, a deep
// link or refresh on a SPA-owned path must boot the SPA at the right view
// instead of 404ing. The server serves index.html for every SPA-owned path; the
// JS router parses location.pathname client-side.
func TestSPAServesDeepLinks(t *testing.T) {
	const indexBody = "<!doctype html><div id=app></div>"
	spaFS := &fstest.MapFS{"index.html": {Data: []byte(indexBody)}}
	s := newSPAServer(t, spaFS)

	for _, path := range []string{
		"/loops/agentloop",
		"/loops/agentloop/health",
		"/forge-api",
		"/repos",
		"/repos/agentloop",
		"/issues/agentloop/123",
		"/issues/agentloop/123/plan-diff",
		"/issues/agentloop/123/runs/run-20260101T000000.000000000Z",
	} {
		w := get(t, s, path)
		if w.Code != http.StatusOK {
			t.Errorf("GET %s status %d, want 200 — body=%s", path, w.Code, w.Body.String())
			continue
		}
		if ct := w.Header().Get("Content-Type"); ct != "text/html; charset=utf-8" {
			t.Errorf("GET %s content-type = %q", path, ct)
		}
		if w.Body.String() != indexBody {
			t.Errorf("GET %s body = %q, want SPA index", path, w.Body.String())
		}
	}
}
