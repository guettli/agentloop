package docsite

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

func testContent() fstest.MapFS {
	return fstest.MapFS{
		"a.md": {Data: []byte("# Alpha\n\nfirst page with a [link](/docs/beta).\n")},
		"b.md": {Data: []byte("# Beta\n\n| col |\n|-----|\n| gfm |\n")},
		"c.md": {Data: []byte("# Gamma\n\n```mermaid\nflowchart TD\n  A --> B\n```\n")},
	}
}

func testPages() []Page {
	return []Page{
		{Slug: "alpha", Title: "Alpha", File: "a.md"},
		{Slug: "beta", Title: "Beta", File: "b.md"},
		{Slug: "gamma", Title: "Gamma", File: "c.md"},
	}
}

func serve(t *testing.T, s *Site, path string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, path, nil)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}

func TestServesIndexAndPages(t *testing.T) {
	s, err := New(testContent(), testPages())
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// Empty path serves the first page (the index).
	w := serve(t, s, "/")
	if w.Code != http.StatusOK {
		t.Fatalf("index status %d", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); ct != "text/html; charset=utf-8" {
		t.Errorf("content-type = %q", ct)
	}
	body := w.Body.String()
	if !strings.Contains(body, "<h1 id=\"alpha\">Alpha</h1>") {
		t.Errorf("index missing rendered heading with auto ID; body=%s", body)
	}
	// The sidebar links every page and marks the current one.
	if !strings.Contains(body, `href="/docs/beta"`) {
		t.Errorf("index missing nav link to beta")
	}
	if !strings.Contains(body, `aria-current="page"`) {
		t.Errorf("index missing current-page marker")
	}

	// GFM tables render (extension wired).
	wb := serve(t, s, "/beta")
	if !strings.Contains(wb.Body.String(), "<table>") {
		t.Errorf("GFM table not rendered; body=%s", wb.Body.String())
	}
}

// TestMermaidBlocksAreRenderable checks that fenced mermaid code blocks reach
// the browser as <code class="language-mermaid"> — the shape the shell's inline
// script rewrites into a <pre class="mermaid"> for mermaid.js — and that the
// loader itself is wired into every page.
func TestMermaidBlocksAreRenderable(t *testing.T) {
	s, err := New(testContent(), testPages())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	w := serve(t, s, "/gamma")
	body := w.Body.String()
	if !strings.Contains(body, `<code class="language-mermaid">`) {
		t.Errorf("mermaid fence not tagged with language-mermaid class; body=%s", body)
	}
	if !strings.Contains(body, "mermaid.esm.min.mjs") {
		t.Errorf("mermaid loader script missing from page shell; body=%s", body)
	}
}

func TestToleratesMdSuffixAnd404(t *testing.T) {
	s, err := New(testContent(), testPages())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if w := serve(t, s, "/alpha.md"); w.Code != http.StatusOK {
		t.Errorf("GET /alpha.md status %d, want 200", w.Code)
	}
	if w := serve(t, s, "/nope"); w.Code != http.StatusNotFound {
		t.Errorf("GET /nope status %d, want 404", w.Code)
	}
}

func TestNewRejectsBadManifests(t *testing.T) {
	cases := map[string][]Page{
		"empty":     {},
		"emptySlug": {{Slug: "", Title: "x", File: "a.md"}},
		"dupSlug":   {{Slug: "a", Title: "x", File: "a.md"}, {Slug: "a", Title: "y", File: "b.md"}},
		"missing":   {{Slug: "a", Title: "x", File: "does-not-exist.md"}},
	}
	for name, pages := range cases {
		if _, err := New(testContent(), pages); err == nil {
			t.Errorf("%s: New returned nil error, want failure", name)
		}
	}
}
