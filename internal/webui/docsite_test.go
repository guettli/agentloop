package webui

import (
	"net/http"
	"testing"

	"github.com/guettli/agentloop/internal/otelstore"
	"github.com/guettli/agentloop/internal/webui/store"
)

// stubDocs records the path it received so the routing test can assert the
// /docs/ prefix is stripped before the docs handler sees the request.
type stubDocs struct{ gotPath string }

func (d *stubDocs) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d.gotPath = r.URL.Path
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("doc page"))
}

func newDocsServer(t *testing.T, docs http.Handler) *Server {
	t.Helper()
	s, err := New(Config{
		RPID:      "localhost",
		Origins:   []string{"http://localhost"},
		Data:      NewData(storeFromDir(t, t.TempDir()), t.TempDir()),
		Store:     store.New(t.TempDir()),
		OTelStore: otelstore.NewMemoryStore(),
		Docs:      docs,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s
}

// TestDocsServedUnauthenticated covers the core requirement: /docs is public
// (no session cookie) and the /docs/ prefix is stripped before the handler.
func TestDocsServedUnauthenticated(t *testing.T) {
	docs := &stubDocs{}
	s := newDocsServer(t, docs)

	w := get(t, s, "/docs/concepts")
	if w.Code != http.StatusOK {
		t.Fatalf("GET /docs/concepts status %d, want 200 (no auth) — body=%s", w.Code, w.Body.String())
	}
	if docs.gotPath != "concepts" {
		t.Errorf("docs handler saw path %q, want prefix stripped to %q", docs.gotPath, "concepts")
	}

	// Bare /docs redirects into the trailing-slash subtree.
	wr := get(t, s, "/docs")
	if wr.Code != http.StatusMovedPermanently {
		t.Fatalf("GET /docs status %d, want 301 redirect", wr.Code)
	}
	if loc := wr.Header().Get("Location"); loc != "/docs/" {
		t.Errorf("redirect Location = %q, want /docs/", loc)
	}
}

// TestDocsDisabledLeavesPrefixUnrouted: with no Docs handler the /docs prefix is
// not owned by anything (the SPA catch-all doesn't claim it), so it 404s.
func TestDocsDisabledLeavesPrefixUnrouted(t *testing.T) {
	s := newDocsServer(t, nil)
	if w := get(t, s, "/docs/concepts"); w.Code != http.StatusNotFound {
		t.Fatalf("GET /docs/concepts status %d, want 404 when docs disabled", w.Code)
	}
}
