package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestResolveDocs guards the embedded content ↔ manifest contract: every page
// in docsPages must have its source embedded and render cleanly. A drift (a
// renamed file, a manifest slug pointing at nothing) fails here rather than
// silently disabling /docs at runtime.
func TestResolveDocs(t *testing.T) {
	h := resolveDocs("test")
	if h == nil {
		t.Fatal("resolveDocs returned nil; embedded docs and docsPages drifted")
	}
	// The mux strips the /docs/ prefix before the handler sees the request, so
	// exercise the handler with the already-stripped slug.
	for _, p := range docsPages {
		r := httptest.NewRequest(http.MethodGet, "/"+p.Slug, nil)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Errorf("page %q: status %d, want 200", p.Slug, w.Code)
		}
		if !strings.Contains(w.Body.String(), p.Title) {
			t.Errorf("page %q: rendered body missing title %q", p.Slug, p.Title)
		}
	}
}
