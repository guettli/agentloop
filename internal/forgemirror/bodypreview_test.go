package forgemirror

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// TestBodyPreview pins the behaviour ported from the SPA's client-side
// BodyPreview() (issue #1451), including the two places this deliberately
// differs from it.
func TestBodyPreview(t *testing.T) {
	long := ""
	for range 200 {
		long += "x"
	}

	for _, tc := range []struct {
		name string
		in   string
		want string
	}{
		{"empty", "", ""},
		{"whitespace only", "\n  \n\t\n", ""},
		{"first prose line", "hello world\nsecond", "hello world"},
		{"leading blank lines skipped", "\n\n  real line\n", "real line"},
		{"html comment skipped", "<!-- hidden -->\nvisible", "visible"},
		{"heading markers stripped", "## Plan", "Plan"},
		{"quote markers stripped", "> quoted", "quoted"},
		{"list markers stripped", "- item one", "item one"},
		// The marker run stops at the first space, in both this and the
		// TypeScript it replaces (`^[#>\\-*]+\\s*` cannot cross the space to
		// reach the second "-"), so the remaining "-" is part of the text.
		{"marker run stops at the first space", "#> - mixed", "- mixed"},
		{"inner whitespace kept", "  a  b  ", "a  b"},
		{"crlf line ending", "a\r\nb", "a"},
		{"tab after marker", "#\thello", "hello"},
		// Again the marker run cannot cross the space, so only the first ">"
		// is stripped -- matching the TypeScript.
		{"nested quote markers", "> > x", "> x"},
		{"list marker then dash", "- - a", "- a"},
		// Both this and the TypeScript strip a leading "*" as a list marker, so
		// markdown emphasis gets mangled. Pinned as a known wart rather than
		// silently changed: fixing it is a rendering change of its own.
		{"emphasis is mangled, as before", "**emphasis** text", "emphasis** text"},
		// Deliberate difference 1: a marker-only line no longer blanks the
		// preview; the TypeScript returned "" here.
		{"horizontal rule skips to prose", "---\nactual plan text", "actual plan text"},
		{"bare hash skips to prose", "#\nactual plan text", "actual plan text"},
		{"only markers, nothing after", "---\n***\n", ""},
		// Cap: 140 runes kept as-is, longer truncates to 137 + ellipsis.
		{"exactly at cap", long[:140], long[:140]},
		{"over cap truncates", long[:141], long[:137] + "…"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := BodyPreview(tc.in); got != tc.want {
				t.Errorf("BodyPreview(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestBodyPreviewCountsRunesNotUTF16Units pins the first documented divergence
// from the TypeScript. It needs an ASTRAL character to say anything: "ä" is one
// rune AND one UTF-16 code unit, so a test built on it passes identically under
// both semantics and pins nothing. An emoji is two UTF-16 units, so the old JS
// `.length > 140` tripped at 70 emoji where this keeps 140.
func TestBodyPreviewCountsRunesNotUTF16Units(t *testing.T) {
	// 140 runes = 280 UTF-16 units. The TypeScript truncated here; this must not.
	in := strings.Repeat("\U0001F600", 140)
	if got := BodyPreview(in); got != in {
		t.Errorf("140 runes should pass through untruncated, got %d runes",
			utf8.RuneCountInString(got))
	}
	// 141 runes must truncate to 137 kept + one ellipsis rune.
	got := BodyPreview(strings.Repeat("\U0001F600", 141))
	if n := utf8.RuneCountInString(got); n != 138 {
		t.Errorf("got %d runes, want 138 (137 + ellipsis)", n)
	}
	if !strings.HasSuffix(got, "\u2026") {
		t.Errorf("truncated preview should end in U+2026, got %q", got)
	}
	// The point of counting runes: never emit a split character. Checked with
	// utf8.ValidString rather than scanning for U+FFFD, which ranging a string
	// yields only for already-invalid input and so could never fail here.
	if !utf8.ValidString(got) {
		t.Errorf("truncation produced invalid UTF-8: %q", got)
	}
}
