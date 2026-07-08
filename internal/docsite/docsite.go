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
	"fmt"
	"html/template"
	"io/fs"
	"net/http"
	"strings"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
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
	pages     []Page
	rendered  map[string][]byte // slug -> full HTML page
	indexSlug string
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
		var body bytes.Buffer
		if err := md.Convert(src, &body); err != nil {
			return nil, fmt.Errorf("docsite: render %q: %w", p.File, err)
		}
		// body is goldmark output from first-party markdown embedded in the
		// binary, so wrapping it as trusted template.HTML is safe here.
		full, err := s.renderShell(p, template.HTML(body.String()))
		if err != nil {
			return nil, fmt.Errorf("docsite: shell %q: %w", p.File, err)
		}
		s.rendered[p.Slug] = full
	}
	return s, nil
}

// ServeHTTP resolves the request path (already stripped of the /docs/ prefix by
// the mux) to a page and writes its pre-rendered HTML. The empty path and the
// bare index slug both serve the first page; anything else 404s.
func (s *Site) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	slug := strings.Trim(r.URL.Path, "/")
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
nav.side ul{list-style:none;margin:0;padding:0}
nav.side li{margin:.15rem 0}
nav.side a{display:block;padding:.35rem .6rem;border-radius:var(--radius);color:var(--fg)}
nav.side a:hover{background:var(--panel);text-decoration:none}
nav.side a.current{background:var(--panel-2);color:var(--accent);font-weight:600}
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
    <ul>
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
