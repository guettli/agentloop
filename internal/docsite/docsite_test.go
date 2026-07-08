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
	}
}

func testPages() []Page {
	return []Page{
		{Slug: "alpha", Title: "Alpha", File: "a.md"},
		{Slug: "beta", Title: "Beta", File: "b.md"},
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
