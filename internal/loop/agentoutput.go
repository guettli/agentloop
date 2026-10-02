package loop

// Validation of a successful run's final message before it becomes a stored
// artifact (issue #1413).
//
// ParseResult is a faithful transcript parser: whatever prose followed the last
// tool_call update becomes Result.Text. When the model emits its tool-call
// framing *as prose* — "</tool_call>", "<parameter=file_path>" and friends — the
// run still looks successful (a terminal result plus non-empty text), so the
// loop happily published that framing into the issue's plan block and advanced
// the label to loop/plan-done. Nothing errored; a failed plan was recorded as a
// successful one.
//
// The policy decision ("this is not a usable artifact") lives here, next to the
// loop's other such policies, rather than in internal/agent.

import (
	"fmt"
	"strings"

	"github.com/guettli/agentloop/internal/config"
)

// leakedToolMarkupTokens are the literal control tokens that mean the model
// emitted its tool-call framing as prose. Matched case-insensitively against
// text with HTML comments and code spans removed, so a plan, review or chat
// reply that merely *discusses* the syntax (as this very issue's body does)
// still publishes normally.
//
// Every token here is unambiguous: a closing tag, or an opener up to the "="
// that only tool-call framing writes. Bare pseudo-tags such as "<Read>" are
// deliberately absent — they are too close to legitimate HTML and Go generics
// to be safe — and the bare "<invoke"/"<parameter" openers are handled
// separately (see leakedToolMarkupLineTokens).
var leakedToolMarkupTokens = []string{
	"</tool_call>",
	"<tool_call>",
	"</function>",
	"<function=",
	"<parameter=",
	"</parameter>",
	"<invoke name=",
	"</invoke>",
}

// leakedToolMarkupLineTokens are openers that are real leaks when the model
// emits them, but are also ordinary prose elsewhere: "List<Parameter>" in Java
// generics and "Map<string, Invoke>" both contain "<parameter"/"<invoke". They
// are therefore matched only at the start of a line (leading whitespace
// allowed), which is where a leaked tool call writes them and where a generic
// type argument mid-sentence never appears.
//
// Dropping them entirely would be safe too — a real leak trips an unambiguous
// token above anyway — but a lone "<parameter name=...>" line is a clear leak
// worth naming, and anchoring costs nothing.
var leakedToolMarkupLineTokens = []string{
	"<invoke",
	"<parameter",
}

// leakedToolMarkup returns the first tool-call control token found in text
// outside HTML comments and code spans, or "" when the text carries none.
// "First" is by position; at the same position the longest token wins, so a
// leak is named by the most specific token ("<parameter=" rather than
// "<parameter").
func leakedToolMarkup(text string) string {
	hay := strings.ToLower(stripCodeSpans(stripHTMLComments(text)))
	best, bestAt := "", -1
	consider := func(tok string, at int) {
		if at < 0 {
			return
		}
		if bestAt < 0 || at < bestAt || (at == bestAt && len(tok) > len(best)) {
			best, bestAt = tok, at
		}
	}
	for _, tok := range leakedToolMarkupTokens {
		consider(tok, strings.Index(hay, tok))
	}
	for _, tok := range leakedToolMarkupLineTokens {
		consider(tok, indexAtLineStart(hay, tok))
	}
	return best
}

// indexAtLineStart returns the offset of the first occurrence of tok that
// begins a line in s (ignoring leading whitespace on that line), or -1. s is
// expected to be lower-cased already, as tok is.
func indexAtLineStart(s, tok string) int {
	for off := 0; off <= len(s); {
		line := s[off:]
		if nl := strings.IndexByte(line, '\n'); nl >= 0 {
			line = line[:nl]
		}
		trimmed := strings.TrimLeft(line, " \t")
		if strings.HasPrefix(trimmed, tok) {
			return off + len(line) - len(trimmed)
		}
		off += len(line) + 1
	}
	return -1
}

// leakedMarkupReason renders the human-facing reason for a tok returned by
// leakedToolMarkup. One helper so the escalation comment, the plan-defect
// string and the three non-plan sinks all name the defect the same way.
func leakedMarkupReason(tok string) string {
	return "the final message leaked raw tool-call markup (`" + tok + "`)"
}

// planTextDefect returns a human-readable reason why text is not a usable
// plan, or "" when it is acceptable. The rules, in order:
//
//  1. nothing but whitespace — there is no plan at all;
//  2. leaked tool-call markup outside comments and code spans;
//  3. nothing left after stripping HTML comments and code spans — catches a
//     leak that arrived wholly inside a fence, which rule 2 skips by design.
//
// There is deliberately no minimum-substance floor: "Rename the flag; no other
// changes." is a perfectly good plan. Rule 3 is plan-only (the plan replaces
// the issue description, so a comment-only or fence-only body is a defect);
// other prompt kinds use leakedToolMarkup alone, so a review or chat reply
// that is legitimately just a code block is unaffected.
func planTextDefect(text string) string {
	if strings.TrimSpace(text) == "" {
		return "the final message was empty"
	}
	if tok := leakedToolMarkup(text); tok != "" {
		return leakedMarkupReason(tok)
	}
	if strings.TrimSpace(stripCodeSpans(stripHTMLComments(text))) == "" {
		return "the final message contained no plan text (only HTML comments and/or code blocks)"
	}
	return ""
}

// PlanTextDefect is the exported form of planTextDefect so the Web UI can warn
// about a plan block that was stored broken (by a run that predates the
// finishOne guard) using the identical rules instead of growing a second,
// drifting copy.
func PlanTextDefect(text string) string { return planTextDefect(text) }

// storedOutputDefect returns a human-readable reason why a successful run's
// final message must not become a stored artifact, or "" when it is acceptable.
//
// An UpdateIssueBody prompt (the plan) gets the full planTextDefect rule set:
// its output replaces a managed block in the issue description and decides the
// terminal label, so an empty or comment-only message is a defect of its own.
// Every other prompt is checked for leaked tool-call markup only — the
// empty-message cases that matter for those (a triage close, a review verdict,
// a report) already have their own guards, and an empty comment-style result is
// a legitimate, harmless outcome.
func storedOutputDefect(p *config.Prompt, text string) string {
	if p.UpdateIssueBody {
		return planTextDefect(text)
	}
	if tok := leakedToolMarkup(text); tok != "" {
		return leakedMarkupReason(tok)
	}
	return ""
}

// rejectedQuoteLimit bounds how much of a rejected final message the escalation
// comment quotes. Enough for a human to judge the defect from the issue alone,
// short enough that a multi-kilobyte leak does not bury the comment.
const rejectedQuoteLimit = 400

// outputRejectedNote renders the escalation comment for a run whose final
// message storedOutputDefect rejected: what was wrong, that nothing was
// published and the label was not advanced, and a bounded quote of the rejected
// text so the reader can judge without opening the run's transcript. fail()
// appends the restart footer and the Web UI deep-link.
//
// The quote is an indented code block rather than a fenced one: the rejected
// text routinely contains fences of its own, which would terminate a fence here
// and spill the leak into the rendered comment.
func outputRejectedNote(p *config.Prompt, why, text string) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "agentloop: the %s run's final message was rejected — %s.\n\n", p.Name, why)
	sb.WriteString("Nothing was published and the issue's `loop/*` label was not advanced")
	if p.UpdateIssueBody {
		sb.WriteString("; the previously stored plan block (if any) is untouched")
	}
	sb.WriteString(".\n\nThe rejected text:\n\n")
	sb.WriteString(indentBlock(truncateRunes(text, rejectedQuoteLimit)))
	return sb.String()
}

// truncateRunes returns s shortened to at most max runes, with the same
// "… (truncated)" marker truncateAssistantMessage uses so a reader recognises
// the convention. Cutting on runes (not bytes) keeps a multi-byte character
// from being split into a replacement character.
func truncateRunes(s string, max int) string {
	rs := []rune(s)
	if len(rs) <= max {
		return s
	}
	return strings.TrimRight(string(rs[:max]), " \t\r\n") + " … (truncated)"
}

// indentBlock renders s as a markdown indented code block (four spaces per
// line), so no content inside it can escape into the surrounding comment.
// Returns "" for an empty input.
func indentBlock(s string) string {
	if s == "" {
		return ""
	}
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = "    " + l
	}
	return strings.Join(lines, "\n") + "\n"
}

// stripHTMLComments removes every "<!-- ... -->" span from s. An unterminated
// opener swallows the rest of the string: a managed-block marker whose closing
// tag was lost is still markup, not plan prose.
func stripHTMLComments(s string) string {
	var b strings.Builder
	for {
		start := strings.Index(s, "<!--")
		if start < 0 {
			b.WriteString(s)
			return b.String()
		}
		b.WriteString(s[:start])
		rest := s[start+len("<!--"):]
		end := strings.Index(rest, "-->")
		if end < 0 {
			return b.String()
		}
		s = rest[end+len("-->"):]
	}
}

// stripCodeSpans removes markdown code from s: fenced blocks (``` or ~~~, any
// fence length, optionally indented, with or without an info string) and inline
// backtick spans. Fence lines and their contents are dropped; the prose lines
// around them are kept as separate lines, so no token can be forged across the
// gap a removed block leaves behind.
//
// Ignoring code spans is load-bearing, not cosmetic, and the trap is
// self-referential: issue #1413's own body quotes tool-call markup as prose
// examples, as will every future issue, plan or review discussing this
// detector. Such text must publish normally.
func stripCodeSpans(s string) string {
	var out []string
	fence := ""
	for _, line := range strings.Split(s, "\n") {
		marker := fenceMarker(line)
		if fence == "" {
			if marker != "" {
				fence = marker
				continue
			}
			out = append(out, stripInlineCode(line))
			continue
		}
		// Inside a fence: only a marker of the same kind, at least as long as
		// the opener, closes it. Everything else is code and is dropped.
		if marker != "" && marker[0] == fence[0] && len(marker) >= len(fence) {
			fence = ""
		}
	}
	return strings.Join(out, "\n")
}

// fenceMarker returns the run of backticks or tildes opening/closing a fenced
// code block on line (e.g. "```"), or "" when line is not a fence line. Up to
// three leading spaces are allowed, matching CommonMark.
func fenceMarker(line string) string {
	i := 0
	for i < len(line) && i < 3 && line[i] == ' ' {
		i++
	}
	if i >= len(line) || (line[i] != '`' && line[i] != '~') {
		return ""
	}
	c := line[i]
	n := 0
	for i+n < len(line) && line[i+n] == c {
		n++
	}
	if n < 3 {
		return ""
	}
	return strings.Repeat(string(c), n)
}

// stripInlineCode removes inline `code` spans from one line. An unterminated
// opening backtick drops the remainder of the line — a half-written span is not
// prose we want to search for control tokens either way.
func stripInlineCode(line string) string {
	var b strings.Builder
	for {
		start := strings.IndexByte(line, '`')
		if start < 0 {
			b.WriteString(line)
			return b.String()
		}
		b.WriteString(line[:start])
		// Match the opener's backtick run so a ``double`` span closes correctly.
		n := 0
		for start+n < len(line) && line[start+n] == '`' {
			n++
		}
		closer := strings.Repeat("`", n)
		rest := line[start+n:]
		end := strings.Index(rest, closer)
		if end < 0 {
			return b.String()
		}
		line = rest[end+n:]
	}
}
