package webui

import (
	"strings"
	"testing"
)

func TestRenderPromptHTML(t *testing.T) {
	src := []byte(strings.Join([]string{
		"# Issue #993: Show prompt nicer",
		"",
		"See https://example.com/thing for details.",
		"",
		"[a link](https://example.org)",
		"",
		"<script>alert(1)</script>",
		"",
		"[danger](javascript:alert(2))",
	}, "\n"))

	out, err := renderPromptHTML("demo", 993, "run-x", src)
	if err != nil {
		t.Fatalf("renderPromptHTML: %v", err)
	}
	html := string(out)

	// Common page chrome: a real HTML document with a title.
	for _, want := range []string{"<!doctype html>", "<title>prompt.md · demo #993 · run-x</title>", "<h1"} {
		if !strings.Contains(html, want) {
			t.Errorf("rendered page missing %q\n%s", want, html)
		}
	}

	// Breadcrumbs link back into the SPA for the run, issue and repo (#996);
	// prompt.md itself is the current page and stays plain text.
	for _, want := range []string{
		`<a href="/loops/demo">demo</a>`,
		`<a href="/issues/demo/993">#993</a>`,
		`<a href="/issues/demo/993/runs/run-x">run-x</a>`,
		`<span class="current">prompt.md</span>`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("breadcrumb missing %q\n%s", want, html)
		}
	}

	// Bare URLs become clickable links (the point of #993).
	if !strings.Contains(html, `<a href="https://example.com/thing"`) {
		t.Errorf("bare URL was not linkified:\n%s", html)
	}
	if !strings.Contains(html, `<a href="https://example.org"`) {
		t.Errorf("markdown link was not rendered:\n%s", html)
	}

	// The prompt is agent-controlled, so injected markup must not survive: raw
	// HTML is dropped and dangerous link schemes are stripped.
	if strings.Contains(html, "<script>alert(1)</script>") {
		t.Errorf("raw <script> was not neutralized:\n%s", html)
	}
	if strings.Contains(html, "javascript:alert(2)") {
		t.Errorf("javascript: URL was not filtered:\n%s", html)
	}
}

func TestRenderStderrHTML(t *testing.T) {
	src := []byte("panic: boom\ngoroutine 1 [running]:\n<script>alert(1)</script> a & b\n")

	out, err := renderStderrHTML("demo", 1005, "run-x", src)
	if err != nil {
		t.Fatalf("renderStderrHTML: %v", err)
	}
	html := string(out)

	// Common page chrome: a real HTML document with a title and heading.
	for _, want := range []string{"<!doctype html>", "<title>stderr · demo #1005 · run-x</title>", "<h1>stderr</h1>", `<pre class="log">`} {
		if !strings.Contains(html, want) {
			t.Errorf("rendered page missing %q\n%s", want, html)
		}
	}

	// Breadcrumbs link back into the SPA for the run, issue and repo; stderr
	// itself is the current page and stays plain text.
	for _, want := range []string{
		`<a href="/loops/demo">demo</a>`,
		`<a href="/issues/demo/1005">#1005</a>`,
		`<a href="/issues/demo/1005/runs/run-x">run-x</a>`,
		`<span class="current">stderr</span>`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("breadcrumb missing %q\n%s", want, html)
		}
	}

	// stderr is agent-controlled log text, so it is shown verbatim with markup
	// escaped rather than interpreted — no injection path.
	if strings.Contains(html, "<script>alert(1)</script>") {
		t.Errorf("raw <script> in log was not escaped:\n%s", html)
	}
	for _, want := range []string{"panic: boom", "&lt;script&gt;alert(1)&lt;/script&gt;", "a &amp; b"} {
		if !strings.Contains(html, want) {
			t.Errorf("escaped log body missing %q\n%s", want, html)
		}
	}
}

func TestRenderStderrHTMLEmpty(t *testing.T) {
	out, err := renderStderrHTML("demo", 1005, "run-x", []byte("  \n\t"))
	if err != nil {
		t.Fatalf("renderStderrHTML: %v", err)
	}
	html := string(out)
	if !strings.Contains(html, `<p class="empty">(stderr is empty)</p>`) {
		t.Errorf("blank stderr did not render the empty placeholder:\n%s", html)
	}
	if strings.Contains(html, `<pre class="log">`) {
		t.Errorf("blank stderr should not render a <pre> block:\n%s", html)
	}
}
