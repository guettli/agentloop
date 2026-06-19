package loop

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	forges "github.com/git-pkgs/forge"

	"github.com/guettli/agentloop/internal/config"
)

// publishPlanPR is the plan-prompt path for postResult: it upserts the plan
// markdown into a managed block inside the issue body itself. Re-running the
// plan prompt replaces the block in place, so the issue description always
// shows the most recent plan.
//
// Idempotent: a re-trigger overwrites the same block; an unchanged plan
// produces an unchanged body. No PR is opened — feedback is collected from
// issue comments by pollPRFeedbackOne.
func (r *Runner) publishPlanPR(ctx context.Context, p *config.Prompt, issue forges.Issue, text string) error {
	fresh, err := r.Tracker.GetIssue(ctx, issue.Number)
	if err != nil {
		return fmt.Errorf("get issue for body update: %w", err)
	}
	body := prependManagedSection(fresh.Body, planSectionMarker(p.Name), ensureTrailingNewline(text))
	return r.Tracker.UpdateIssueBody(ctx, issue.Number, body)
}

// ensureTrailingNewline guarantees the managed-block content ends with one
// newline so the closing "<!-- /agentloop:... -->" sits on its own line
// instead of being glued to the last line of the plan.
func ensureTrailingNewline(s string) string {
	if s == "" {
		return ""
	}
	if strings.HasSuffix(s, "\n") {
		return s
	}
	return s + "\n"
}

// prependManagedSection rewrites the section delimited by
// "<!-- <marker> -->" / "<!-- /<marker> -->" to content. If the markers
// exist, the section is replaced in place (preserving its current
// position). If they are absent, the section is inserted at the TOP of
// body — used by the plan flow so the plan is visible at the top of the
// issue.
func prependManagedSection(body, marker, content string) string {
	openTag := "<!-- " + marker + " -->"
	closeTag := "<!-- /" + marker + " -->"
	section := openTag + "\n" + content + "\n" + closeTag

	start := strings.Index(body, openTag)
	if start < 0 {
		return prependBody(body, section)
	}
	rel := strings.Index(body[start+len(openTag):], closeTag)
	if rel < 0 {
		return prependBody(body, section)
	}
	end := start + len(openTag) + rel + len(closeTag)
	return body[:start] + section + body[end:]
}

// prependBody inserts section above body, separated by a blank line. An
// empty body becomes just the section. Leading newlines in body are
// trimmed so the section always appears at line 0.
func prependBody(body, section string) string {
	body = strings.TrimLeft(body, "\n")
	if body == "" {
		return section + "\n"
	}
	return section + "\n\n" + body
}

// appendManagedSection rewrites the section delimited by
// "<!-- <marker> -->" / "<!-- /<marker> -->" to content. If the markers
// exist, the section is replaced in place (preserving its current
// position — so a user who moved the block elsewhere keeps it there). If
// they are absent, the section is appended at the BOTTOM of body — used by
// the waiting-on-dependencies flow so the note appears below the issue's
// own description, matching the convention shown in #248.
func appendManagedSection(body, marker, content string) string {
	openTag := "<!-- " + marker + " -->"
	closeTag := "<!-- /" + marker + " -->"
	section := openTag + "\n" + content + "\n" + closeTag

	start := strings.Index(body, openTag)
	if start < 0 {
		return appendBody(body, section)
	}
	rel := strings.Index(body[start+len(openTag):], closeTag)
	if rel < 0 {
		return appendBody(body, section)
	}
	end := start + len(openTag) + rel + len(closeTag)
	return body[:start] + section + body[end:]
}

// appendBody inserts section below body, separated by a blank line. An
// empty body becomes just the section. Trailing newlines in body are
// trimmed so the section always sits flush against the issue text.
func appendBody(body, section string) string {
	body = strings.TrimRight(body, "\n")
	if body == "" {
		return section + "\n"
	}
	return body + "\n\n" + section + "\n"
}

// stripManagedSection removes the "<!-- <marker> -->" / "<!-- /<marker> -->"
// block from body if present, along with the blank line that separated it
// from the surrounding text. Returns body unchanged when the markers are
// absent (or malformed — open tag without close tag).
func stripManagedSection(body, marker string) string {
	openTag := "<!-- " + marker + " -->"
	closeTag := "<!-- /" + marker + " -->"

	start := strings.Index(body, openTag)
	if start < 0 {
		return body
	}
	rel := strings.Index(body[start+len(openTag):], closeTag)
	if rel < 0 {
		return body
	}
	end := start + len(openTag) + rel + len(closeTag)
	// Eat one immediately-following newline so a section originally
	// inserted with a trailing "\n" does not leave a blank line behind.
	if end < len(body) && body[end] == '\n' {
		end++
	}
	// If the block started after a blank-line separator, eat the leading
	// "\n\n" that appendBody/prependBody inserted to space it from the
	// surrounding text, so removing the block leaves the body tidy.
	trimStart := start
	for trimStart > 0 && body[trimStart-1] == '\n' {
		trimStart--
	}
	// Preserve at most one trailing newline of whatever came before, so
	// the issue body keeps its usual paragraph break.
	if trimStart < start {
		trimStart++
	}
	return body[:trimStart] + body[end:]
}

// recordCodePR persists the code PR's number and HTML URL into per-issue
// meta when they differ from what is already on disk. Best-effort: the
// keys exist so the Web UI can link to the PR (issue #135), so a write
// error is logged via the returned error but should not block the caller.
func recordCodePR(st codePRWriter, number int, url string) error {
	if number <= 0 {
		return nil
	}
	want := strconv.Itoa(number)
	if cur, ok, _ := st.Get(codePRNumberKey); !ok || cur != want {
		if err := st.Set(codePRNumberKey, want); err != nil {
			return err
		}
	}
	if url == "" {
		return nil
	}
	if cur, ok, _ := st.Get(codePRURLKey); !ok || cur != url {
		if err := st.Set(codePRURLKey, url); err != nil {
			return err
		}
	}
	return nil
}

// storeGetter is the read-only slice of meta.Store some helpers need.
// Defined as an interface so tests can exercise them without a full meta
// directory on disk.
type storeGetter interface {
	Get(key string) (string, bool, error)
}

// codePRWriter is the read/write slice of meta.Store recordCodePR needs.
type codePRWriter interface {
	storeGetter
	Set(key, value string) error
}
