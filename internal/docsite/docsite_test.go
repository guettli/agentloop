package docsite

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

func testContent() fstest.MapFS {
	return fstest.MapFS{
		"a.md": {Data: []byte("# Alpha\n\nfirst page with a [link](/docs/beta) and mentions config.yaml here.\n\n## Alpha section\n\nmore alpha body.\n")},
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

// TestServesSearchIndex checks that /search-index.json is a JSON array with one
// entry per page, containing the raw markdown text (so a query like
// "config.yaml" matches verbatim) and the auto-generated heading IDs the client
// links to.
func TestServesSearchIndex(t *testing.T) {
	s, err := New(testContent(), testPages())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	w := serve(t, s, "/search-index.json")
	if w.Code != http.StatusOK {
		t.Fatalf("search-index status %d", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/json; charset=utf-8" {
		t.Errorf("content-type = %q", ct)
	}
	var entries []struct {
		Slug     string `json:"slug"`
		Title    string `json:"title"`
		Headings []struct {
			Level int    `json:"level"`
			Text  string `json:"text"`
			ID    string `json:"id"`
		} `json:"headings"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &entries); err != nil {
		t.Fatalf("invalid JSON: %v\nbody=%s", err, w.Body.String())
	}
	if len(entries) != 3 {
		t.Fatalf("got %d entries, want 3", len(entries))
	}
	byslug := map[string]int{}
	for i, e := range entries {
		byslug[e.Slug] = i
	}
	alpha, ok := byslug["alpha"]
	if !ok {
		t.Fatalf("alpha entry missing; slugs=%v", byslug)
	}
	if entries[alpha].Title != "Alpha" {
		t.Errorf("alpha title = %q, want Alpha", entries[alpha].Title)
	}
	if !strings.Contains(entries[alpha].Text, "config.yaml") {
		t.Errorf("alpha text should include raw markdown so `config.yaml` matches; got %q", entries[alpha].Text)
	}
	// Headings for a page include both the H1 title and the subsection, each
	// with an ID we can link to.
	var alphaHeadingIDs []string
	for _, h := range entries[alpha].Headings {
		alphaHeadingIDs = append(alphaHeadingIDs, h.ID)
	}
	if len(entries[alpha].Headings) < 2 {
		t.Errorf("expected at least 2 headings for alpha, got %d", len(entries[alpha].Headings))
	}
	foundSection := false
	for _, h := range entries[alpha].Headings {
		if h.Text == "Alpha section" && h.ID == "alpha-section" {
			foundSection = true
		}
	}
	if !foundSection {
		t.Errorf("alpha heading with text/ID `Alpha section`/`alpha-section` missing; got IDs=%v", alphaHeadingIDs)
	}
}

// TestShellIncludesSearchUI guards that every rendered page ships the search
// input and results container the inline script wires up. A silent regression
// here would leave the docs with no search entry point.
func TestShellIncludesSearchUI(t *testing.T) {
	s, err := New(testContent(), testPages())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	body := serve(t, s, "/").Body.String()
	if !strings.Contains(body, `id="docsearch-input"`) {
		t.Errorf("shell missing search input; body=%s", body)
	}
	if !strings.Contains(body, `id="docsearch-results"`) {
		t.Errorf("shell missing search results container; body=%s", body)
	}
	if !strings.Contains(body, "/docs/search-index.json") {
		t.Errorf("shell missing fetch URL for the search index; body=%s", body)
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
