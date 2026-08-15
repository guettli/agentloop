package webui

import (
	"bytes"
	"fmt"
	"html/template"
	"net/url"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
)

// promptMarkdown renders the run prompt (prompt.md) into HTML. The prompt is
// agent/user-controlled text — built from an issue body and comments — so it is
// rendered with goldmark's *default* (safe) renderer: raw HTML blocks and inline
// tags are dropped and dangerous link schemes (javascript:, vbscript:, data:, …)
// are filtered, leaving injected markup no way to execute. GFM's linkify turns
// bare URLs into clickable links, which is the point of the nicer view (#993).
var promptMarkdown = goldmark.New(
	goldmark.WithExtensions(extension.GFM),
	goldmark.WithParserOptions(parser.WithAutoHeadingID()),
)

// crumb is one breadcrumb link. A crumb with an empty Href is the current
// page, rendered as plain text rather than a link.
type crumb struct {
	Label string
	Href  string
}

// fileCrumbs builds the repo → issue → run → file breadcrumb trail shared by
// the rendered run-file pages. The final file crumb has no Href, so it renders
// as the current page. URLs mirror the SPA routes in frontend/src/lib/router.ts.
func fileCrumbs(loop string, number int, run, file string) []crumb {
	issue := fmt.Sprintf("/issues/%s/%d", url.PathEscape(loop), number)
	return []crumb{
		{Label: loop, Href: "/loops/" + url.PathEscape(loop)},
		{Label: fmt.Sprintf("#%d", number), Href: issue},
		{Label: run, Href: fmt.Sprintf("%s/runs/%s", issue, url.PathEscape(run))},
		{Label: file},
	}
}

// renderPromptHTML converts prompt.md source into a self-contained, styled HTML
// document so the raw-file endpoint renders it in-tab instead of dumping plain
// markdown text. Styling mirrors the docs site (frontend/src/app.css palette) so
// the page feels part of the same app.
//
// The header carries breadcrumbs (repo → issue → run → prompt.md) linking back
// into the SPA so the reader can jump up from the raw file to the run, issue or
// repo it belongs to (#996).
func renderPromptHTML(loop string, number int, run string, src []byte) ([]byte, error) {
	var body bytes.Buffer
	if err := promptMarkdown.Convert(src, &body); err != nil {
		return nil, err
	}
	// body is goldmark output from the safe renderer (no WithUnsafe), so
	// wrapping it as trusted template.HTML does not reintroduce an XSS path.
	return renderFilePage(
		fmt.Sprintf("prompt.md · %s #%d · %s", loop, number, run),
		fileCrumbs(loop, number, run, "prompt.md"),
		template.HTML(body.String()),
	)
}

// renderStderrHTML wraps a run's captured stderr in the same styled shell as the
// prompt view so the raw-file endpoint reads nicely instead of dumping plain
// text (#1005). Unlike the prompt, stderr is log output, not markdown, so it is
// shown verbatim in a monospace <pre> block. The bytes are agent-controlled, so
// they are passed to the body template as a plain string: html/template escapes
// them, leaving no injection path. Empty stderr renders a muted placeholder
// instead of a blank page.
func renderStderrHTML(loop string, number int, run string, src []byte) ([]byte, error) {
	var body bytes.Buffer
	err := stderrBodyTmpl.Execute(&body, struct {
		Content string
		Empty   bool
	}{
		Content: string(src),
		Empty:   len(bytes.TrimSpace(src)) == 0,
	})
	if err != nil {
		return nil, err
	}
	// stderrBodyTmpl escaped the agent-controlled content, so the assembled
	// body is safe to mark as trusted HTML for the shell.
	return renderFilePage(
		fmt.Sprintf("stderr · %s #%d · %s", loop, number, run),
		fileCrumbs(loop, number, run, "stderr"),
		template.HTML(body.String()),
	)
}

// renderFilePage assembles one rendered run-file page from the shared shell.
func renderFilePage(title string, crumbs []crumb, body template.HTML) ([]byte, error) {
	var page bytes.Buffer
	err := pageTmpl.Execute(&page, struct {
		Title  string
		Crumbs []crumb
		Body   template.HTML
	}{
		Title:  title,
		Crumbs: crumbs,
		Body:   body,
	})
	if err != nil {
		return nil, err
	}
	return page.Bytes(), nil
}

// stderrBodyTmpl renders the <main> body for the stderr page. Content is a plain
// string, so html/template escapes it inside the <pre>.
var stderrBodyTmpl = template.Must(template.New("stderrBody").Parse(
	`<h1>stderr</h1>
{{- if .Empty}}
<p class="empty">(stderr is empty)</p>
{{- else}}
<pre class="log">{{.Content}}</pre>
{{- end}}`))

// pageTmpl is the standalone page shell shared by the rendered run-file views.
// Styling is inlined so the page is fully self-contained (no asset routes) and
// works behind any TLS/auth proxy, the same posture as the docs site shell.
var pageTmpl = template.Must(template.New("filePage").Parse(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>{{.Title}}</title>
<style>
:root{--bg:#0f1115;--panel:#171a21;--panel-2:#1f242d;--border:#2a3038;--fg:#e6e9ef;--muted:#9aa4b2;--accent:#4f8cff;--radius:8px;color-scheme:dark}
*{box-sizing:border-box}
body{margin:0;background:var(--bg);color:var(--fg);font:15px/1.6 system-ui,-apple-system,"Segoe UI",Roboto,sans-serif}
a{color:var(--accent);text-decoration:none}
a:hover{text-decoration:underline}
header.topbar{display:flex;align-items:center;gap:1rem;padding:.75rem 1.25rem;border-bottom:1px solid var(--border);background:var(--panel);position:sticky;top:0;z-index:10}
header.topbar .brand{font-weight:700;letter-spacing:.02em;font-size:1.05rem}
header.topbar nav.crumbs{color:var(--muted);display:flex;flex-wrap:wrap;gap:.4rem;align-items:center;min-width:0}
header.topbar nav.crumbs .sep{color:var(--border)}
header.topbar nav.crumbs .current{color:var(--fg)}
main.content{max-width:820px;margin:0 auto;padding:1.5rem 1.25rem;overflow-wrap:break-word}
main.content h1{margin-top:0;line-height:1.25}
main.content h2{margin-top:2rem;padding-top:.4rem;border-top:1px solid var(--border)}
main.content h1,main.content h2,main.content h3{scroll-margin-top:4rem}
main.content code{background:var(--panel-2);border:1px solid var(--border);border-radius:4px;padding:.1em .35em;font-size:.9em}
main.content pre{background:var(--panel);border:1px solid var(--border);border-radius:var(--radius);padding:1rem;overflow-x:auto}
main.content pre code{background:none;border:none;padding:0;font-size:.85rem;line-height:1.45}
main.content pre.log{white-space:pre-wrap;overflow-wrap:anywhere;font-family:ui-monospace,SFMono-Regular,Menlo,Consolas,monospace;font-size:.85rem;line-height:1.45}
main.content p.empty{color:var(--muted);font-style:italic}
main.content table{border-collapse:collapse;display:block;overflow-x:auto;max-width:100%}
main.content th,main.content td{border:1px solid var(--border);padding:.45rem .7rem;text-align:left}
main.content th{background:var(--panel)}
main.content blockquote{border-left:3px solid var(--border);margin:1rem 0;padding:.2rem 1rem;color:var(--muted)}
main.content img{max-width:100%}
</style>
</head>
<body>
<header class="topbar">
  <a class="brand" href="/">AgentLoop</a>
  <nav class="crumbs" aria-label="Breadcrumb">
{{- range .Crumbs}}
    <span class="sep">/</span>
{{- if .Href}}
    <a href="{{.Href}}">{{.Label}}</a>
{{- else}}
    <span class="current">{{.Label}}</span>
{{- end}}
{{- end}}
  </nav>
</header>
<main class="content">
{{.Body}}
</main>
</body>
</html>
`))
