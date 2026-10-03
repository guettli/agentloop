package webui

import "testing"

// TestBodyPreview pins the behaviour ported from the SPA's client-side
// bodyPreview() (issue #1451), including the two places this deliberately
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
			if got := bodyPreview(tc.in); got != tc.want {
				t.Errorf("bodyPreview(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// Deliberate difference 2: truncation is rune-based, so it never splits a
// multi-byte character into invalid UTF-8.
func TestBodyPreviewTruncatesOnRuneBoundaries(t *testing.T) {
	in := ""
	for range 200 {
		in += "ä" // 2 bytes, 1 rune
	}
	got := bodyPreview(in)
	wantRunes := 137 + 1 // 137 kept + the ellipsis
	if n := len([]rune(got)); n != wantRunes {
		t.Errorf("got %d runes, want %d", n, wantRunes)
	}
	for i, r := range got {
		if r == '�' {
			t.Fatalf("invalid UTF-8 produced at byte %d: %q", i, got)
		}
	}
}
