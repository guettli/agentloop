package loop

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	forges "github.com/git-pkgs/forge"

	"github.com/guettli/agentloop/internal/config"
)

// pendingFeedbackComment is the on-disk representation of one feedback
// comment carried across the resumed plan-prompt run. Only the fields the
// follow-up comment needs are persisted (author login, comment body, the
// numeric ID and HTML URL for the back-link). See pendingPlanFeedbackKey.
type pendingFeedbackComment struct {
	ID      int64  `json:"id"`
	Author  string `json:"author"`
	Body    string `json:"body"`
	HTMLURL string `json:"html_url,omitempty"`
}

// encodePendingFeedback returns the JSON form of cs persisted under
// pendingPlanFeedbackKey. Returns "" for an empty input so the caller can
// skip the write — there is no pending feedback to remember in that case.
func encodePendingFeedback(cs []forges.Comment) (string, error) {
	if len(cs) == 0 {
		return "", nil
	}
	out := make([]pendingFeedbackComment, 0, len(cs))
	for _, c := range cs {
		out = append(out, pendingFeedbackComment{
			ID:      c.ID,
			Author:  c.Author.Login,
			Body:    c.Body,
			HTMLURL: c.HTMLURL,
		})
	}
	b, err := json.Marshal(out)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// decodePendingFeedback parses the JSON written by encodePendingFeedback.
// Returns (nil, nil) for the empty / absent case so the caller treats a
// missing key the same as "no pending feedback".
func decodePendingFeedback(s string) ([]pendingFeedbackComment, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, nil
	}
	var out []pendingFeedbackComment
	if err := json.Unmarshal([]byte(s), &out); err != nil {
		return nil, err
	}
	return out, nil
}

// extractManagedSection returns the body text between the
// "<!-- <marker> -->" and "<!-- /<marker> -->" tags, with the leading/
// trailing newline (added by prependManagedSection) trimmed. Returns ""
// when the section is absent or malformed (open without close). Used to
// snapshot the current plan-block before a resume so publishPlanPR can
// diff it against the agent's revised plan.
func extractManagedSection(body, marker string) string {
	openTag := "<!-- " + marker + " -->"
	closeTag := "<!-- /" + marker + " -->"
	start := strings.Index(body, openTag)
	if start < 0 {
		return ""
	}
	contentStart := start + len(openTag)
	rel := strings.Index(body[contentStart:], closeTag)
	if rel < 0 {
		return ""
	}
	inner := body[contentStart : contentStart+rel]
	return strings.Trim(inner, "\n")
}

// hasManagedSection reports whether body carries a well-formed
// "<!-- <marker> -->" / "<!-- /<marker> -->" managed block. A lone open tag
// without its matching close (malformed, e.g. truncated by a hand edit) does
// not count. Used to tell whether the loop stamped one of its managed blocks
// on a PR body without caring about the block's contents.
func hasManagedSection(body, marker string) bool {
	openTag := "<!-- " + marker + " -->"
	closeTag := "<!-- /" + marker + " -->"
	start := strings.Index(body, openTag)
	if start < 0 {
		return false
	}
	return strings.Contains(body[start+len(openTag):], closeTag)
}

// publishPlanPR is the plan-prompt path for postResult: it upserts the plan
// markdown into a managed block inside the issue body itself. Re-running the
// plan prompt replaces the block in place, so the issue description always
// shows the most recent plan.
//
// Idempotent: a re-trigger overwrites the same block; an unchanged plan
// produces an unchanged body. No PR is opened — feedback is collected from
// issue comments by pollPRFeedbackOne.
//
// Returns the label the caller should transition the issue to on success:
// QuestionsLabel when the just-published body still contains an open
// "## Questions" numbered list (and the prompt declared one), OutputLabel
// otherwise. Returns "" when no body update happened — which means exactly
// that, and NOT "do not advance the label": the caller treats "" as "no
// override" and keeps the route target it already computed. This doc comment
// used to promise the opposite ("the caller then leaves the issue's label
// alone"), a guarantee finishOne never implemented, so an empty plan reached
// loop/plan-done with no plan block at all (issue #1413).
//
// Unusable plan text no longer reaches here: finishOne rejects it (empty,
// leaked tool-call markup, comments/code only) via storedOutputDefect BEFORE
// postResult is called, escalating to NeedSupervisor without transitioning. The
// empty-text early return below stays as a defensive non-overwrite guard.
//
// When the run was a feedback-resume (pollPRFeedbackOne wrote
// pendingPlanFeedbackKey + pendingPlanPrevKey), the loop also posts a
// follow-up issue comment quoting the addressed feedback and linking to a
// before/after view in the AgentLoop Web UI — so the user sees that their
// feedback was processed, knows *which* comments were processed (more may
// have arrived in the meantime) and can jump straight to the diff
// (issue #516).
func (r *Runner) publishPlanPR(ctx context.Context, p *config.Prompt, issue forges.Issue, text string) (string, error) {
	// Defence in depth: finishOne already escalates an empty plan before calling
	// postResult (issue #1413), so this should be unreachable from the label
	// lane. Keep it anyway — never overwrite a good previous plan block with an
	// empty one (issue #576). It does not, and never did, stop the label
	// transition; that is finishOne's job.
	if strings.TrimSpace(text) == "" {
		slog.WarnContext(ctx, "plan text is empty, leaving issue body unchanged",
			"component", "plan", "issue", issue.Number)
		return "", nil
	}
	fresh, err := r.Tracker.GetIssue(ctx, issue.Number)
	if err != nil {
		return "", fmt.Errorf("get issue for body update: %w", err)
	}
	// Wrap the "## Questions" section (if any) in a collapsed <details> block
	// pointing at the AgentLoop UI so the forge-rendered issue body does not
	// leak a long numbered list above the plan and the reviewer sees a jump
	// straight to the inline answer form (issue #887).
	wrapped := wrapPlanQuestions(text, r.Repo.Name, issue.Number)
	prev := extractManagedSection(fresh.Body, planSectionMarker(p.Name))
	body := prependManagedSection(fresh.Body, planSectionMarker(p.Name), ensureTrailingNewline(wrapped))
	if err := r.Tracker.UpdateIssueBody(ctx, issue.Number, body); err != nil {
		return "", err
	}
	// Persist the immediately-prior plan so the Web UI plan-diff page can
	// render a before/after view (issue #593). Skip the first-ever plan
	// (no previous revision) and re-emitted plans that did not actually
	// change (nothing to diff). Best-effort: a meta write failure must not
	// fail the plan update itself — the body is already written.
	if prev != "" && strings.TrimSpace(prev) != strings.TrimSpace(wrapped) {
		if err := r.store(issue.Number).Set(planPrevBodyKey, prev); err != nil {
			slog.ErrorContext(ctx, "persist previous plan body failed",
				"component", "plan", "issue", issue.Number, "key", planPrevBodyKey, "err", err)
		}
	}
	// Best-effort: a failure to post the feedback-addressed comment must not
	// fail the plan update itself — the plan body is already written.
	r.maybePostPlanFeedbackComment(ctx, issue.Number, wrapped)
	// Pick the terminal label. QuestionsLabel wins when the freshly-published
	// body still has an open questions list; otherwise the ready-to-code
	// OutputLabel. This is the seam that makes "plan is ready" and "plan
	// still needs your answers" externally distinguishable (issue #899).
	if p.QuestionsLabel != "" && hasOpenQuestions(wrapped) {
		return p.QuestionsLabel, nil
	}
	return p.OutputLabel, nil
}

// maybePostPlanFeedbackComment posts a follow-up comment referencing the
// feedback the just-completed plan resume worked on, links to a diff view
// in the AgentLoop Web UI, and wipes the pending-feedback meta keys. A
// no-op when the keys are absent (e.g. the first-ever plan run, or a
// non-feedback re-trigger) or when the revised plan is byte-equal to the
// pre-resume plan (nothing useful to announce, but still wipe the keys so
// the next round starts clean). Best-effort: every failure is logged, not
// returned, because the plan body update has already succeeded by the
// time this is called.
func (r *Runner) maybePostPlanFeedbackComment(ctx context.Context, number int, newPlan string) {
	st := r.store(number)
	rawFeedback, hasFeedback, err := st.Get(pendingPlanFeedbackKey)
	if err != nil {
		slog.ErrorContext(ctx, "read pending plan feedback failed",
			"component", "plan", "issue", number, "key", pendingPlanFeedbackKey, "err", err)
		return
	}
	prevPlan, hasPrev, err := st.Get(pendingPlanPrevKey)
	if err != nil {
		slog.ErrorContext(ctx, "read pending plan revision failed",
			"component", "plan", "issue", number, "key", pendingPlanPrevKey, "err", err)
		return
	}
	if !hasFeedback || !hasPrev {
		return
	}
	// Wipe the pending keys up-front so a subsequent failure (forge error
	// on CreateComment, malformed JSON) does not leave stale state behind
	// that could trigger a duplicate comment on a later, unrelated, plan
	// re-trigger.
	defer func() {
		_ = st.Delete(pendingPlanFeedbackKey)
		_ = st.Delete(pendingPlanPrevKey)
	}()

	if strings.TrimSpace(prevPlan) == strings.TrimSpace(newPlan) {
		return // no observable change; nothing to announce
	}

	forwarded, err := decodePendingFeedback(rawFeedback)
	if err != nil {
		slog.ErrorContext(ctx, "decode pending plan feedback failed",
			"component", "plan", "issue", number, "key", pendingPlanFeedbackKey, "err", err)
		return
	}
	body := renderPlanFeedbackComment(r.Repo.Name, number, forwarded)
	if err := r.Tracker.CreateComment(ctx, number, body); err != nil {
		slog.ErrorContext(ctx, "post plan-feedback comment failed",
			"component", "plan", "issue", number, "err", err)
	}
}

// renderPlanFeedbackComment formats the follow-up comment posted by
// publishPlanPR after a feedback-resume succeeded. The body starts with
// agentloopCommentPrefix so filterCommentsByAuthor and
// filterNewFeedbackComments drop it from snapshot diffs and from the
// feedback-forwarding pipeline — otherwise the comment we just posted
// would itself look like new maintainer feedback on the next tick and
// re-launch the loop. The "Open plan diff" link uses uiLinkBaseURL so all
// AgentLoop UI deep-links share one base. The "Feedback addressed" section
// lists a compact reference to each addressed comment rather than re-quoting
// its body: the originals sit right above in the thread, so copying their
// text verbatim is pure duplication that bloats the comment and burns tokens.
func renderPlanFeedbackComment(loopName string, number int, forwarded []pendingFeedbackComment) string {
	var sb strings.Builder
	sb.WriteString(agentloopCommentPrefix)
	sb.WriteString(" revised the plan in response to your feedback.\n\n")
	fmt.Fprintf(&sb, "[Open plan diff in AgentLoop UI](%s/issues/%s/%d/plan-diff)\n\n",
		uiLinkBaseURL, loopName, number)
	sb.WriteString("### Feedback addressed\n\n")
	for _, c := range forwarded {
		writeAddressedFeedbackRef(&sb, c)
	}
	return sb.String()
}

// writeAddressedFeedbackRef renders one addressed feedback comment as a single
// bullet line referencing its author and source. The reference links back to
// the comment when an HTMLURL is known; otherwise it falls back to
// "comment <ID>". The comment body is deliberately not re-quoted — the reader
// can follow the link to the original.
func writeAddressedFeedbackRef(sb *strings.Builder, c pendingFeedbackComment) {
	if c.HTMLURL != "" {
		fmt.Fprintf(sb, "- @%s ([comment %d](%s))\n", c.Author, c.ID, c.HTMLURL)
		return
	}
	fmt.Fprintf(sb, "- @%s (comment %d)\n", c.Author, c.ID)
}

// questionsHeading is the exact heading the planning agent writes above its
// numbered list of open questions (see internal/config/defaults/plan.md).
const questionsHeading = "## Questions"

// hasOpenQuestions reports whether text contains an open questions block:
// a "## Questions" heading (either bare or already wrapped in the
// <details>/<summary> block wrapPlanQuestions produces) followed by at
// least one numbered list item before the next H1/H2 heading.
//
// A bare heading with no items counts as "resolved" — mirrors
// extractQuestions in frontend/src/lib/questions.ts, which returns an empty
// list in that case and lets the UI treat the plan as done. This is what
// lets the planning agent flip an issue back to the ready-to-code label
// just by stripping the numbered items (or the whole block) on its next
// revision, without needing to know which label it will land on.
func hasOpenQuestions(text string) bool {
	lines := strings.Split(text, "\n")
	start := -1
	for i, line := range lines {
		if strings.TrimRight(line, " \t") == questionsHeading {
			start = i
			break
		}
	}
	if start < 0 {
		return false
	}
	for i := start + 1; i < len(lines); i++ {
		l := lines[i]
		// Terminate the block at the next H1 or H2 (same rule as
		// wrapPlanQuestions and frontend/src/lib/questions.ts).
		if len(l) >= 2 && l[0] == '#' && (l[1] == ' ' || (l[1] == '#' && len(l) >= 3 && l[2] == ' ')) {
			return false
		}
		if isNumberedItem(l) {
			return true
		}
	}
	return false
}

// HasOpenQuestions is the exported form of hasOpenQuestions so the Web UI can
// decide whether an issue's plan block still carries an actionable numbered
// questions list without duplicating the parsing (issue #1001).
func HasOpenQuestions(text string) bool { return hasOpenQuestions(text) }

// planQuestionsSummaryMarker is the stable phrase in the interactive <summary>
// line wrapPlanQuestions emits. neutralizePlanQuestions keys off it to find the
// actionable summary (the one carrying the "answer them in the AgentLoop UI"
// deep-link) without matching the neutral summary it swaps in.
const planQuestionsSummaryMarker = "The planning agent has open questions"

// neutralPlanQuestionsSummary is the historical <summary> neutralizePlanQuestions
// swaps in once the issue has left the plan stage: it keeps the collapsed
// numbered list as a record but drops the "answer them in the AgentLoop UI"
// deep-link, so an issue that has moved on to coding no longer advertises a
// dead answer action in its forge body (issue #1001).
const neutralPlanQuestionsSummary = "<summary>📋 Planning questions (from the plan stage)</summary>"

// neutralizePlanQuestions rewrites the interactive "answer them in the AgentLoop
// UI" <summary> in the plan managed block delimited by marker (see
// wrapPlanQuestions) into neutralPlanQuestionsSummary, so an issue that has moved
// past the plan stage stops advertising a dead answer-link in its forge body
// while the questions stay readable on expand. Returns body unchanged when the
// block is absent or its summary has already been neutralised — so the per-tick
// reconcile that calls it stays idempotent.
func neutralizePlanQuestions(body, marker string) string {
	section := extractManagedSection(body, marker)
	if section == "" {
		return body
	}
	lines := strings.Split(section, "\n")
	changed := false
	for i, line := range lines {
		if strings.Contains(line, planQuestionsSummaryMarker) {
			lines[i] = neutralPlanQuestionsSummary
			changed = true
		}
	}
	if !changed {
		return body
	}
	return prependManagedSection(body, marker, ensureTrailingNewline(strings.Join(lines, "\n")))
}

// applyStalePlanQuestions neutralises the interactive "answer them in the
// AgentLoop UI" summary in every UpdateIssueBody prompt's plan block once the
// issue has left that prompt's stage, so a code-done issue no longer advertises
// a dead answer-link (issue #1001). A block is left untouched while the issue's
// current loop/* label is still one of the owning prompt's own stage labels
// (input, in-process, output, questions) — that is the window in which the
// answer form is genuinely actionable. A no-op for issues sitting in the plan
// stage and for blocks that are absent or already neutral.
func (r *Runner) applyStalePlanQuestions(body string, issue forges.Issue) string {
	current := map[string]bool{}
	for _, l := range loopLabels(issue) {
		current[l] = true
	}
	for _, p := range r.Repo.Prompts {
		if !p.UpdateIssueBody {
			continue
		}
		if promptStageActive(p, current) {
			continue
		}
		body = neutralizePlanQuestions(body, planSectionMarker(p.Name))
	}
	return body
}

// promptStageActive reports whether any of the current loop/* labels is one of
// p's own stage labels (input, in-process, output, questions). It is the seam
// that decides whether p's plan questions are still answerable — see
// applyStalePlanQuestions.
func promptStageActive(p *config.Prompt, current map[string]bool) bool {
	for _, l := range []string{p.InputLabel, p.InProcessLabel, p.OutputLabel, p.QuestionsLabel} {
		if l != "" && current[l] {
			return true
		}
	}
	return false
}

// isNumberedItem reports whether line begins a markdown numbered-list item
// like "1. …" or "  10. …" (any leading whitespace, digits, a dot, then a
// space). Mirrors the numberedRe used by extractQuestions in
// frontend/src/lib/questions.ts.
func isNumberedItem(line string) bool {
	i := 0
	for i < len(line) && (line[i] == ' ' || line[i] == '\t') {
		i++
	}
	digits := 0
	for i < len(line) && line[i] >= '0' && line[i] <= '9' {
		i++
		digits++
	}
	if digits == 0 {
		return false
	}
	if i >= len(line) || line[i] != '.' {
		return false
	}
	i++
	if i >= len(line) || line[i] != ' ' {
		return false
	}
	return true
}

// wrapPlanQuestions rewrites a plan text so its "## Questions" section (the
// numbered list of open questions the planning agent may emit — see
// internal/config/defaults/plan.md) is collapsed inside an HTML <details>
// block whose <summary> deep-links to the AgentLoop UI's inline answer form.
// Answering via forge comments is inconvenient; the UI has a per-question
// input right at the top of the page.
//
// Returns text unchanged when no "## Questions" heading is present, and is a
// no-op if the section has already been wrapped (the agent's next revision
// will still produce a plain heading, so this stays idempotent across
// re-emits).
//
// The block boundaries mirror the extractor in frontend/src/lib/questions.ts:
// the heading is exactly "## Questions", and the next H1 or H2 (or end of
// text) terminates the block.
func wrapPlanQuestions(text, loopName string, number int) string {
	lines := strings.Split(text, "\n")
	start := -1
	for i, line := range lines {
		if strings.TrimRight(line, " \t") == questionsHeading {
			start = i
			break
		}
	}
	if start < 0 {
		return text
	}
	// A previous run may already have wrapped the block; leave it alone so
	// the UI-link stays put and the block does not accumulate wrappers.
	// Walk backwards past the <summary>...</summary> line(s) and any blanks
	// looking for the <details> opener that would signal an existing wrap.
	for i := start - 1; i >= 0; i-- {
		l := strings.ToLower(strings.TrimSpace(lines[i]))
		if l == "" || strings.HasPrefix(l, "<summary") || strings.HasPrefix(l, "</summary") {
			continue
		}
		if strings.HasPrefix(l, "<details") {
			return text
		}
		break
	}
	end := len(lines)
	for i := start + 1; i < len(lines); i++ {
		l := lines[i]
		if len(l) >= 2 && l[0] == '#' && (l[1] == ' ' || (l[1] == '#' && len(l) >= 3 && l[2] == ' ')) {
			end = i
			break
		}
	}
	link := fmt.Sprintf("%s/issues/%s/%d#questions", uiLinkBaseURL, loopName, number)
	summary := fmt.Sprintf(
		"🤔 The planning agent has open questions — <a href=%q>answer them in the AgentLoop UI</a> (or expand to read them here)",
		link,
	)
	var b strings.Builder
	for i := range start {
		b.WriteString(lines[i])
		b.WriteByte('\n')
	}
	b.WriteString("<details>\n")
	b.WriteString("<summary>")
	b.WriteString(summary)
	b.WriteString("</summary>\n\n")
	// Trim trailing blank lines inside the block so the closing </details>
	// sits flush with the last question — GitHub still renders the numbered
	// list correctly with the blank line above and below it.
	blockEnd := end
	for blockEnd > start+1 && strings.TrimSpace(lines[blockEnd-1]) == "" {
		blockEnd--
	}
	for i := start; i < blockEnd; i++ {
		b.WriteString(lines[i])
		b.WriteByte('\n')
	}
	b.WriteString("\n</details>\n")
	if end < len(lines) {
		// Preserve the blank line that separated the section from the next
		// heading (if any) by emitting a blank line then the remainder.
		b.WriteByte('\n')
		for i := end; i < len(lines); i++ {
			b.WriteString(lines[i])
			if i < len(lines)-1 {
				b.WriteByte('\n')
			}
		}
	} else {
		// Drop the trailing newline we just added — the caller may append
		// one via ensureTrailingNewline and we do not want to double it.
		out := b.String()
		return strings.TrimRight(out, "\n")
	}
	return strings.TrimRight(b.String(), "\n")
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

// forceTopManagedSection rewrites the "<!-- <marker> -->"/"<!-- /<marker> -->"
// block so it always sits at the very top of body. Unlike
// prependManagedSection — which preserves an existing block's position so a
// maintainer who deliberately moved it keeps the repositioning — this helper
// first strips any existing instance, then prepends a fresh one. Used by the
// AgentLoop UI-link reconciler so the deep-link to the agent's per-issue
// view stays at the top of the issue even after another managed block (the
// plan section is the common case) has been prepended above it on a later
// tick (issue #538).
func forceTopManagedSection(body, marker, content string) string {
	return prependManagedSection(stripManagedSection(body, marker), marker, content)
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

// recordCodePRCIStatus persists the most recent CI verdict observed for the
// recorded code PR when it differs from what is already on disk. status is
// one of tracker.CIStatus{Success,Failure,Pending}; empty values are ignored
// so a "no signal yet" tick does not clobber an earlier verdict. Best-effort:
// the key exists so the Web UI can show a "CI running / green / failed" chip
// (issue #920), so a write error is returned but should not block the caller.
func recordCodePRCIStatus(st codePRWriter, status string) error {
	if status == "" {
		return nil
	}
	if cur, ok, _ := st.Get(codePRCIStatusKey); ok && cur == status {
		return nil
	}
	return st.Set(codePRCIStatusKey, status)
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
