package forgemirror

import "strings"

// BodyPreviewMaxRunes caps the one-line preview stored in issues.body_preview.
// 140 matches what the SPA truncated to when it still received whole bodies,
// so moving the work here does not change what a loop-view row renders.
const BodyPreviewMaxRunes = 140

// BodyPreview reduces an issue body to the single line a loop-view row shows:
// the first non-empty line that is not an HTML comment, with one leading run of
// markdown heading/quote/list markers stripped, capped at BodyPreviewMaxRunes.
//
// Lives here, next to the column it fills, because it must run on every write
// that changes a body (UpsertIssue and SetIssueBody) and the stored value is
// what every reader now uses. It was previously computed per read in the web
// UI's wire layer (issue #1451), which meant fetching the whole body for every
// issue on every event sweep -- the cost #1452 is about.
//
// Two deliberate differences from the TypeScript this originally came from:
//
//   - Truncation counts RUNES, not UTF-16 code units. Slicing code units can
//     split a character and emit invalid UTF-8.
//   - A line that is ONLY markers (a "---" horizontal rule, a bare "#") no
//     longer blanks the preview; it skips to the next line with prose on it.
//     Agent-written plans open with a rule often enough that the old behaviour
//     showed an empty preview for them.
//
// Whitespace trimming follows Go's unicode.IsSpace, which disagrees with
// JavaScript's String.trim() on U+FEFF (JS trims, Go does not) and U+0085 (Go
// trims, JS does not). Only reachable for a body whose first line is one of
// those, hence noted rather than worked around.
func BodyPreview(body string) string {
	for line := range strings.SplitSeq(body, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "<!--") {
			continue
		}
		line = strings.TrimLeft(line, "#>-*")
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		// Cut at 137 and append one ellipsis rune, so a truncated preview is
		// 138 runes. The 137 is inherited from the original three-character
		// "...", kept so the rendered width does not change.
		//
		// Walks rune boundaries rather than building []rune(line): a
		// single-line machine-written paragraph can be tens of kilobytes, and
		// converting it whole would allocate 4 bytes per rune.
		cut, n := -1, 0
		for i := range line {
			if n == BodyPreviewMaxRunes-3 {
				cut = i
			}
			n++
			if n > BodyPreviewMaxRunes {
				return line[:cut] + "…"
			}
		}
		return line
	}
	return ""
}
