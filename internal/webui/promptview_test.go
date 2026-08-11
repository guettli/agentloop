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

	out, err := renderPromptHTML("prompt.md · demo #993 · run-x", src)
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
