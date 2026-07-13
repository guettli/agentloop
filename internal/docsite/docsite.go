// Package docsite renders the AgentLoop documentation — a set of markdown
// pages authored under docs/ (plus the top-level KUBERNETES.md) — into a small,
// self-contained HTML site served at /docs.
//
// The pages are markdown-first: they are browsable as plain files in the repo
// and rendered here with goldmark (GFM + auto heading IDs) into styled HTML
// with a sidebar. The whole site is embedded in the binary by the caller and
// served unauthenticated, the same posture as the OpenAPI viewer at
// /api/v1/docs — the docs are public, read-only content.
package docsite

import (
	"bytes"
	"encoding/json"
	"fmt"
	"html/template"
	"io/fs"
	"net/http"
	"strings"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
)

// Page is one entry in the documentation navigation. Slug is the URL segment
// under /docs/ (e.g. "concepts" → /docs/concepts); the first page in the list
// is also served at /docs/ itself. File is the path of the markdown source
// within the content FS.
type Page struct {
	Slug  string
	Title string
	File  string
}

// Site is the rendered documentation site. It is an http.Handler mounted under
// /docs/ (with the /docs/ prefix stripped) by the Web UI. Every page is
// rendered once at New so a request only writes bytes and a bad manifest fails
// at startup rather than on the first visitor.
type Site struct {
	pages       []Page
	rendered    map[string][]byte // slug -> full HTML page
	indexSlug   string
	searchIndex []byte // JSON payload served at /search-index.json
}

// searchHeading is one heading captured for the client-side search index. The
// ID field is goldmark's auto-generated slug so the client can link directly to
// /docs/<page>#<id>.
type searchHeading struct {
	Level int    `json:"level"`
	Text  string `json:"text"`
	ID    string `json:"id"`
}

// searchEntry is one page's contribution to the search index. Text is the raw
// markdown source so a query like "config.yaml" hits code samples verbatim; the
// corpus is tiny (the whole embedded docs tree is well under 100 KB) so we
// ship the whole thing to the browser rather than building a real inverted
// index.
type searchEntry struct {
	Slug     string          `json:"slug"`
	Title    string          `json:"title"`
	Headings []searchHeading `json:"headings"`
	Text     string          `json:"text"`
}

// New renders every page in the manifest from content and returns the site.
// It fails if a manifest is empty, a slug is empty or duplicated, or a source
// file is missing or fails to render — the "fail instead of guessing" rule:
// a broken docs build is caught here, not served as a blank page.
func New(content fs.FS, pages []Page) (*Site, error) {
	if len(pages) == 0 {
		return nil, fmt.Errorf("docsite: no pages configured")
	}
	md := goldmark.New(
		goldmark.WithExtensions(extension.GFM),
		goldmark.WithParserOptions(parser.WithAutoHeadingID()),
	)
	s := &Site{
		pages:     pages,
		rendered:  make(map[string][]byte, len(pages)),
		indexSlug: pages[0].Slug,
	}
	entries := make([]searchEntry, 0, len(pages))
	for _, p := range pages {
		if p.Slug == "" {
			return nil, fmt.Errorf("docsite: page %q has an empty slug", p.Title)
		}
		if _, dup := s.rendered[p.Slug]; dup {
			return nil, fmt.Errorf("docsite: duplicate slug %q", p.Slug)
		}
		src, err := fs.ReadFile(content, p.File)
		if err != nil {
			return nil, fmt.Errorf("docsite: read %q: %w", p.File, err)
		}
		// Parse once so we can both render HTML and walk the AST for headings —
		// avoiding a second parse pass and keeping the auto-generated heading
		// IDs consistent between the rendered page and the search results.
		doc := md.Parser().Parse(text.NewReader(src))
		var body bytes.Buffer
		if err := md.Renderer().Render(&body, src, doc); err != nil {
			return nil, fmt.Errorf("docsite: render %q: %w", p.File, err)
		}
		// body is goldmark output from first-party markdown embedded in the
		// binary, so wrapping it as trusted template.HTML is safe here.
		full, err := s.renderShell(p, template.HTML(body.String()))
		if err != nil {
			return nil, fmt.Errorf("docsite: shell %q: %w", p.File, err)
		}
		s.rendered[p.Slug] = full
		entries = append(entries, searchEntry{
			Slug:     p.Slug,
			Title:    p.Title,
			Headings: extractHeadings(doc, src),
			Text:     string(src),
		})
	}
	idxJSON, err := json.Marshal(entries)
	if err != nil {
		return nil, fmt.Errorf("docsite: build search index: %w", err)
	}
	s.searchIndex = idxJSON
	return s, nil
}

// extractHeadings walks doc and collects every heading with its rendered text
// and auto-generated ID. Text nodes inside inline formatting (emphasis, links,
// code spans) are concatenated so the search snippet matches what the reader
// sees.
func extractHeadings(doc ast.Node, src []byte) []searchHeading {
	var out []searchHeading
	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		h, ok := n.(*ast.Heading)
		if !ok {
			return ast.WalkContinue, nil
		}
		var buf strings.Builder
		collectText(h, src, &buf)
		id := ""
		if v, ok := h.AttributeString("id"); ok {
			if b, ok := v.([]byte); ok {
				id = string(b)
			}
		}
		out = append(out, searchHeading{
			Level: h.Level,
			Text:  strings.TrimSpace(buf.String()),
			ID:    id,
		})
		return ast.WalkSkipChildren, nil
	})
	return out
}

// collectText concatenates every ast.Text descendant of n into buf, using the
// original source bytes referenced by each text segment.
func collectText(n ast.Node, src []byte, buf *strings.Builder) {
	for child := n.FirstChild(); child != nil; child = child.NextSibling() {
		if t, ok := child.(*ast.Text); ok {
			buf.Write(t.Segment.Value(src))
			continue
		}
		collectText(child, src, buf)
	}
}

// ServeHTTP resolves the request path (already stripped of the /docs/ prefix by
// the mux) to a page and writes its pre-rendered HTML. The empty path and the
// bare index slug both serve the first page; anything else 404s.
func (s *Site) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	slug := strings.Trim(r.URL.Path, "/")
	if slug == searchIndexPath {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "public, max-age=300")
		_, _ = w.Write(s.searchIndex)
		return
	}
	slug = strings.TrimSuffix(slug, ".md") // tolerate links written as page.md
	if slug == "" {
		slug = s.indexSlug
	}
	html, ok := s.rendered[slug]
	if !ok {
		http.Error(w, "documentation page not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	// Content is embedded in the binary, so it only changes on redeploy; let
	// browsers cache it briefly to smooth navigation across pages.
	w.Header().Set("Cache-Control", "public, max-age=300")
	_, _ = w.Write(html)
}

// searchIndexPath is the URL segment (under /docs/) that serves the JSON
// search corpus. Kept in a constant so the template and the handler can not
// drift.
const searchIndexPath = "search-index.json"

// navLink is one rendered sidebar entry.
type navLink struct {
	Title   string
	Href    string
	Current bool
}

// renderShell wraps a page's rendered body in the site chrome (sidebar + head).
func (s *Site) renderShell(current Page, body template.HTML) ([]byte, error) {
	nav := make([]navLink, 0, len(s.pages))
	for _, p := range s.pages {
		nav = append(nav, navLink{
			Title:   p.Title,
			Href:    "/docs/" + p.Slug,
			Current: p.Slug == current.Slug,
		})
	}
	var buf bytes.Buffer
	err := shellTmpl.Execute(&buf, struct {
		Title string
		Nav   []navLink
		Body  template.HTML
	}{
		Title: current.Title,
		Nav:   nav,
		Body:  body,
	})
	if err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// shellTmpl is the page shell. Styling is inlined so the site is fully
// self-contained (no asset routes, works behind any TLS/auth proxy the same
// way the rest of the binary's HTML does). The palette mirrors the SPA's dark
// theme (frontend/src/app.css) so the docs feel part of the same app.
var shellTmpl = template.Must(template.New("docs").Parse(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>{{.Title}} · AgentLoop docs</title>
<style>
:root{--bg:#0f1115;--panel:#171a21;--panel-2:#1f242d;--border:#2a3038;--fg:#e6e9ef;--muted:#9aa4b2;--accent:#4f8cff;--radius:8px;color-scheme:dark}
*{box-sizing:border-box}
body{margin:0;background:var(--bg);color:var(--fg);font:15px/1.6 system-ui,-apple-system,"Segoe UI",Roboto,sans-serif}
a{color:var(--accent);text-decoration:none}
a:hover{text-decoration:underline}
header.topbar{display:flex;align-items:center;gap:1rem;padding:.75rem 1.25rem;border-bottom:1px solid var(--border);background:var(--panel);position:sticky;top:0;z-index:10}
header.topbar .brand{font-weight:700;letter-spacing:.02em;font-size:1.05rem}
header.topbar .muted{color:var(--muted)}
.layout{display:flex;max-width:1100px;margin:0 auto;gap:2rem;padding:1.5rem 1.25rem;align-items:flex-start}
nav.side{flex:0 0 220px;position:sticky;top:4rem}
nav.side ul.docnav{list-style:none;margin:0;padding:0}
nav.side ul.docnav li{margin:.15rem 0}
nav.side ul.docnav a{display:block;padding:.35rem .6rem;border-radius:var(--radius);color:var(--fg)}
nav.side ul.docnav a:hover{background:var(--panel);text-decoration:none}
nav.side ul.docnav a.current{background:var(--panel-2);color:var(--accent);font-weight:600}
.docsearch{margin:0 0 1rem}
.docsearch input{width:100%;padding:.4rem .6rem;background:var(--panel);color:var(--fg);border:1px solid var(--border);border-radius:var(--radius);font:inherit}
.docsearch input:focus{outline:none;border-color:var(--accent)}
.docsearch-results{margin:.5rem 0 0;padding:0;list-style:none;max-height:60vh;overflow-y:auto;border:1px solid var(--border);border-radius:var(--radius);background:var(--panel)}
.docsearch-results[hidden]{display:none}
.docsearch-results li{border-bottom:1px solid var(--border)}
.docsearch-results li:last-child{border-bottom:none}
.docsearch-results a{display:block;padding:.5rem .6rem;color:var(--fg)}
.docsearch-results a:hover,.docsearch-results a:focus{background:var(--panel-2);text-decoration:none}
.docsearch-results .title{display:block;color:var(--accent);font-weight:600;font-size:.9rem}
.docsearch-results .heading{display:block;color:var(--muted);font-size:.8rem;margin-top:.1rem}
.docsearch-results .snippet{display:block;color:var(--muted);font-size:.8rem;margin-top:.2rem;line-height:1.4;overflow-wrap:break-word}
.docsearch-results .snippet mark{background:rgba(79,140,255,.25);color:var(--fg);padding:0 .1em;border-radius:3px}
.docsearch-results .empty{padding:.5rem .6rem;color:var(--muted);font-size:.85rem}
main.content{flex:1;min-width:0;max-width:760px;overflow-wrap:break-word}
main.content h1{margin-top:0;line-height:1.25}
main.content h2{margin-top:2rem;padding-top:.4rem;border-top:1px solid var(--border)}
main.content h1,main.content h2,main.content h3{scroll-margin-top:4rem}
main.content code{background:var(--panel-2);border:1px solid var(--border);border-radius:4px;padding:.1em .35em;font-size:.9em}
main.content pre{background:var(--panel);border:1px solid var(--border);border-radius:var(--radius);padding:1rem;overflow-x:auto}
main.content pre code{background:none;border:none;padding:0;font-size:.85rem;line-height:1.45}
main.content pre.mermaid{background:none;border:none;padding:.5rem 0;text-align:center;overflow-x:auto}
main.content table{border-collapse:collapse;display:block;overflow-x:auto;max-width:100%}
main.content th,main.content td{border:1px solid var(--border);padding:.45rem .7rem;text-align:left}
main.content th{background:var(--panel)}
main.content blockquote{border-left:3px solid var(--border);margin:1rem 0;padding:.2rem 1rem;color:var(--muted)}
main.content img{max-width:100%}
footer{max-width:1100px;margin:0 auto;padding:1.5rem 1.25rem;border-top:1px solid var(--border);color:var(--muted);font-size:.85rem}
@media(max-width:720px){.layout{flex-direction:column;gap:1rem;align-items:stretch}nav.side{position:static;flex-basis:auto;width:auto}main.content{max-width:none}}
</style>
</head>
<body>
<header class="topbar">
  <a class="brand" href="/">AgentLoop</a>
  <span class="muted">docs</span>
</header>
<div class="layout">
  <nav class="side">
    <form class="docsearch" role="search" onsubmit="return false">
      <label for="docsearch-input" class="sr-only" style="position:absolute;left:-9999px">Search the docs</label>
      <input id="docsearch-input" type="search" placeholder="Search docs…" autocomplete="off" spellcheck="false">
      <ul id="docsearch-results" class="docsearch-results" hidden></ul>
    </form>
    <ul class="docnav">
      {{range .Nav}}<li><a href="{{.Href}}"{{if .Current}} class="current" aria-current="page"{{end}}>{{.Title}}</a></li>{{end}}
    </ul>
  </nav>
  <main class="content">
    {{.Body}}
  </main>
</div>
<footer>
  <a href="/">← Back to the AgentLoop app</a> ·
  <a href="https://github.com/guettli/agentloop">Source on GitHub</a>
</footer>
<script>
// Client-side search: fetch the prebuilt JSON index on first keystroke, then
// filter with case-insensitive substring matching. The corpus is tiny (whole
// docs tree well under 100 KB) so no library, no fuzzy matching — the reader's
// typed string appears verbatim in the doc or it does not. Ranks title >
// heading > body so "features" hits the Features page first.
(function(){
  var input = document.getElementById('docsearch-input');
  var results = document.getElementById('docsearch-results');
  if (!input || !results) return;
  var indexPromise = null;
  function loadIndex(){
    if (!indexPromise){
      indexPromise = fetch('/docs/search-index.json',{credentials:'same-origin'})
        .then(function(r){ if(!r.ok) throw new Error('index '+r.status); return r.json(); });
    }
    return indexPromise;
  }
  function escapeHTML(s){
    return String(s).replace(/[&<>"']/g,function(c){
      return ({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'})[c];
    });
  }
  function snippet(text, q, radius){
    var lower = text.toLowerCase();
    var qlower = q.toLowerCase();
    var idx = lower.indexOf(qlower);
    if (idx < 0) return '';
    var start = Math.max(0, idx - radius);
    var end = Math.min(text.length, idx + q.length + radius);
    var raw = text.slice(start, end);
    var rawLower = raw.toLowerCase();
    var out = '';
    var cursor = 0;
    var pos = rawLower.indexOf(qlower, 0);
    while (pos !== -1){
      out += escapeHTML(raw.slice(cursor, pos)) + '<mark>' + escapeHTML(raw.slice(pos, pos + qlower.length)) + '</mark>';
      cursor = pos + qlower.length;
      pos = rawLower.indexOf(qlower, cursor);
    }
    out += escapeHTML(raw.slice(cursor));
    return (start > 0 ? '…' : '') + out.replace(/\s+/g,' ').trim() + (end < text.length ? '…' : '');
  }
  function rank(pages, q){
    var qlower = q.toLowerCase();
    var hits = [];
    for (var i = 0; i < pages.length; i++){
      var page = pages[i];
      var titleHit = page.title.toLowerCase().indexOf(qlower) >= 0;
      var headingHit = null;
      var headings = page.headings || [];
      for (var j = 0; j < headings.length; j++){
        if (headings[j].text.toLowerCase().indexOf(qlower) >= 0){ headingHit = headings[j]; break; }
      }
      var bodyHit = page.text.toLowerCase().indexOf(qlower) >= 0;
      if (!titleHit && !headingHit && !bodyHit) continue;
      var score = 0;
      if (titleHit) score += 100;
      if (headingHit) score += 50;
      if (bodyHit) score += 10;
      hits.push({page:page, score:score, heading:headingHit, body:bodyHit});
    }
    hits.sort(function(a,b){ return b.score - a.score; });
    return hits.slice(0, 10);
  }
  function render(hits, q){
    if (!hits.length){
      results.innerHTML = '<li class="empty">No matches for “' + escapeHTML(q) + '”.</li>';
      results.hidden = false;
      return;
    }
    var html = '';
    for (var i = 0; i < hits.length; i++){
      var h = hits[i];
      var href = '/docs/' + encodeURIComponent(h.page.slug);
      var headingLine = '';
      var snip = '';
      if (h.heading){
        if (h.heading.id) href += '#' + encodeURIComponent(h.heading.id);
        headingLine = '<span class="heading">' + escapeHTML(h.heading.text) + '</span>';
        snip = snippet(h.heading.text, q, 40) || snippet(h.page.text, q, 40);
      } else if (h.body){
        snip = snippet(h.page.text, q, 40);
      }
      html += '<li><a href="' + href + '">' +
        '<span class="title">' + escapeHTML(h.page.title) + '</span>' +
        headingLine +
        (snip ? '<span class="snippet">' + snip + '</span>' : '') +
        '</a></li>';
    }
    results.innerHTML = html;
    results.hidden = false;
  }
  var debounce;
  input.addEventListener('input', function(){
    clearTimeout(debounce);
    var q = input.value.trim();
    if (!q){ results.hidden = true; results.innerHTML = ''; return; }
    debounce = setTimeout(function(){
      loadIndex().then(function(idx){ render(rank(idx, q), q); })
        .catch(function(){ results.innerHTML = '<li class="empty">Search unavailable.</li>'; results.hidden = false; });
    }, 80);
  });
  input.addEventListener('keydown', function(e){
    if (e.key === 'Escape'){ input.value = ''; results.hidden = true; results.innerHTML = ''; }
  });
  document.addEventListener('click', function(e){
    if (!results.contains(e.target) && e.target !== input){ results.hidden = true; }
  });
  input.addEventListener('focus', function(){ if (input.value.trim()) results.hidden = false; });
})();
</script>
<script type="module">
// Goldmark emits fenced mermaid blocks as <pre><code class="language-mermaid">;
// mermaid.js reads from an element with class "mermaid", so rewrite each block
// before calling run. Loaded from a CDN like the Swagger UI viewer at
// /api/v1/docs — same posture as the rest of the app.
import mermaid from 'https://cdn.jsdelivr.net/npm/mermaid@11/dist/mermaid.esm.min.mjs';
mermaid.initialize({startOnLoad:false,theme:'dark',securityLevel:'strict'});
document.querySelectorAll('pre > code.language-mermaid').forEach((code) => {
  const holder = document.createElement('pre');
  holder.className = 'mermaid';
  holder.textContent = code.textContent;
  code.parentElement.replaceWith(holder);
});
mermaid.run();
</script>
</body>
</html>
`))
