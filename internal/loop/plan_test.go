package loop

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	forges "github.com/git-pkgs/forge"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/lock"
	"github.com/guettli/agentloop/internal/meta"
)

// TestRecordCodePR verifies the code-pr-* meta keys are persisted so the
// Web UI can link to the work product (issue #135). Re-running with the
// same values is a no-op; the keys must reflect any later update.
func TestRecordCodePR(t *testing.T) {
	st := meta.New(t.TempDir())

	if err := recordCodePR(st, 222, "https://example.com/x/y/pull/222"); err != nil {
		t.Fatalf("recordCodePR: %v", err)
	}
	if got, ok, _ := st.Get(codePRNumberKey); !ok || got != "222" {
		t.Errorf("codePRNumberKey = %q ok=%v, want %q true", got, ok, "222")
	}
	if got, ok, _ := st.Get(codePRURLKey); !ok || got != "https://example.com/x/y/pull/222" {
		t.Errorf("codePRURLKey = %q ok=%v, want URL true", got, ok)
	}

	// Number=0 is a no-op (no PR discovered yet).
	if err := recordCodePR(meta.New(t.TempDir()), 0, "ignored"); err != nil {
		t.Fatalf("recordCodePR with number=0: %v", err)
	}

	// Updating an existing record overwrites both keys.
	if err := recordCodePR(st, 333, "https://example.com/x/y/pull/333"); err != nil {
		t.Fatalf("recordCodePR overwrite: %v", err)
	}
	if got, _, _ := st.Get(codePRNumberKey); got != "333" {
		t.Errorf("codePRNumberKey after update = %q, want %q", got, "333")
	}
	if got, _, _ := st.Get(codePRURLKey); got != "https://example.com/x/y/pull/333" {
		t.Errorf("codePRURLKey after update = %q, want updated URL", got)
	}
}

// TestRecordCodePRCIStatus verifies the code-pr-ci-status meta key
// (issue #920) is persisted so the Web UI can render a CI chip next to the
// code-PR link. An empty verdict is ignored (leaves an earlier value alone);
// a value that matches what is already on disk is a no-op; a new verdict
// overwrites the previous one.
func TestRecordCodePRCIStatus(t *testing.T) {
	st := meta.New(t.TempDir())

	// Empty status leaves the key unset — no signal to record.
	if err := recordCodePRCIStatus(st, ""); err != nil {
		t.Fatalf("recordCodePRCIStatus empty: %v", err)
	}
	if _, ok, _ := st.Get(codePRCIStatusKey); ok {
		t.Errorf("codePRCIStatusKey must stay unset for empty status")
	}

	// First real verdict lands on disk.
	if err := recordCodePRCIStatus(st, "pending"); err != nil {
		t.Fatalf("recordCodePRCIStatus pending: %v", err)
	}
	if got, ok, _ := st.Get(codePRCIStatusKey); !ok || got != "pending" {
		t.Errorf("codePRCIStatusKey = %q ok=%v, want %q true", got, ok, "pending")
	}

	// Same value again is a no-op (still the same on disk).
	if err := recordCodePRCIStatus(st, "pending"); err != nil {
		t.Fatalf("recordCodePRCIStatus pending re-run: %v", err)
	}
	if got, _, _ := st.Get(codePRCIStatusKey); got != "pending" {
		t.Errorf("codePRCIStatusKey after re-run = %q, want %q", got, "pending")
	}

	// Empty status after a real value must not clobber it — the poll had
	// no signal this tick and should leave the previous verdict visible.
	if err := recordCodePRCIStatus(st, ""); err != nil {
		t.Fatalf("recordCodePRCIStatus empty after pending: %v", err)
	}
	if got, _, _ := st.Get(codePRCIStatusKey); got != "pending" {
		t.Errorf("empty status must not overwrite; got %q, want %q", got, "pending")
	}

	// A new verdict advances the stored value.
	if err := recordCodePRCIStatus(st, "success"); err != nil {
		t.Fatalf("recordCodePRCIStatus success: %v", err)
	}
	if got, _, _ := st.Get(codePRCIStatusKey); got != "success" {
		t.Errorf("codePRCIStatusKey after update = %q, want %q", got, "success")
	}
}

// TestWrapPlanQuestions covers the "## Questions" -> <details> transform
// applied by publishPlanPR so the numbered question list is collapsed by
// default in the forge-rendered issue body and the summary deep-links to
// the AgentLoop UI's inline answer form (issue #887).
func TestWrapPlanQuestions(t *testing.T) {
	t.Run("no questions returns text unchanged", func(t *testing.T) {
		in := "## Plan\n\n- do a thing\n"
		if got := wrapPlanQuestions(in, "r", 7); got != in {
			t.Errorf("plan without questions must be returned as-is; got:\n%s", got)
		}
	})

	t.Run("wraps questions and links to UI", func(t *testing.T) {
		in := "## Questions\n\n1. First?\n2. Second?\n\n## Plan\n\n- step\n"
		got := wrapPlanQuestions(in, "r", 42)
		for _, want := range []string{
			"<details>",
			`<summary>🤔 The planning agent has open questions — <a href="` + uiLinkBaseURL + `/issues/r/42#questions">answer them in the AgentLoop UI</a> (or expand to read them here)</summary>`,
			"## Questions",
			"1. First?",
			"2. Second?",
			"</details>",
			"## Plan",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("wrapped plan missing %q; got:\n%s", want, got)
			}
		}
		// The <details> block must sit before the plan heading so the
		// collapsed questions do not push the plan below the fold.
		if idx := strings.Index(got, "</details>"); idx < 0 || strings.Index(got, "## Plan") < idx {
			t.Errorf("</details> must precede ## Plan; got:\n%s", got)
		}
		// The heading must live inside the <details> block, not before it.
		if strings.Index(got, "## Questions") < strings.Index(got, "<details>") {
			t.Errorf("## Questions must sit inside the <details> wrapper; got:\n%s", got)
		}
	})

	t.Run("wraps questions when they are the last section", func(t *testing.T) {
		in := "## Plan\n\n- step\n\n## Questions\n\n1. Only question?\n"
		got := wrapPlanQuestions(in, "r", 3)
		if !strings.Contains(got, "<details>") || !strings.Contains(got, "1. Only question?") || !strings.Contains(got, "</details>") {
			t.Errorf("trailing-questions block should still be wrapped; got:\n%s", got)
		}
		// Nothing may sit after </details> when the section runs to the end.
		trimmed := strings.TrimRight(got, "\n")
		if !strings.HasSuffix(trimmed, "</details>") {
			t.Errorf("trailing-questions wrap should end with </details>; got trailing:\n%q", trimmed[max(0, len(trimmed)-40):])
		}
	})

	t.Run("already-wrapped questions are left alone (idempotent)", func(t *testing.T) {
		in := "<details>\n<summary>keep me</summary>\n\n## Questions\n\n1. Q?\n\n</details>\n\n## Plan\n"
		if got := wrapPlanQuestions(in, "r", 1); got != in {
			t.Errorf("pre-wrapped questions must not be double-wrapped; got:\n%s", got)
		}
	})

	t.Run("empty text returns empty", func(t *testing.T) {
		if got := wrapPlanQuestions("", "r", 1); got != "" {
			t.Errorf("empty text must round-trip empty; got %q", got)
		}
	})

	t.Run("preserves blank lines around the numbered list", func(t *testing.T) {
		// GitHub only renders markdown inside <details> when a blank line
		// separates the block from the surrounding HTML tags — verify the
		// wrapper keeps that blank line above and below the list.
		in := "## Questions\n\n1. First?\n\n## Plan\n"
		got := wrapPlanQuestions(in, "r", 1)
		if !strings.Contains(got, "</summary>\n\n## Questions") {
			t.Errorf("blank line missing between </summary> and heading; got:\n%s", got)
		}
		if !strings.Contains(got, "1. First?\n\n</details>") {
			t.Errorf("blank line missing between last item and </details>; got:\n%s", got)
		}
	})
}

// TestNeutralizePlanQuestions covers the reconcile that drops the interactive
// "answer them in the AgentLoop UI" summary once an issue has left the plan
// stage (issue #1001): a wrapped block is rewritten to the neutral summary with
// the numbered list intact, an already-neutral or absent block is a no-op.
func TestNeutralizePlanQuestions(t *testing.T) {
	const marker = "agentloop:plan"

	t.Run("wrapped questions are neutralised, list retained", func(t *testing.T) {
		plan := wrapPlanQuestions("## Questions\n\n1. First?\n2. Second?\n\n## Plan\n", "r", 42)
		body := prependManagedSection("Issue text.\n", marker, ensureTrailingNewline(plan))
		got := neutralizePlanQuestions(body, marker)
		if strings.Contains(got, planQuestionsSummaryMarker) {
			t.Errorf("interactive summary must be gone; got:\n%s", got)
		}
		if strings.Contains(got, "answer them in the AgentLoop UI") {
			t.Errorf("dead answer-link must be dropped; got:\n%s", got)
		}
		for _, want := range []string{
			neutralPlanQuestionsSummary,
			"## Questions",
			"1. First?",
			"2. Second?",
			"## Plan",
			"Issue text.",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("neutralised body missing %q; got:\n%s", want, got)
			}
		}
	})

	t.Run("already-neutral block is a no-op (idempotent)", func(t *testing.T) {
		plan := wrapPlanQuestions("## Questions\n\n1. Q?\n\n## Plan\n", "r", 1)
		body := prependManagedSection("Issue text.\n", marker, ensureTrailingNewline(plan))
		once := neutralizePlanQuestions(body, marker)
		twice := neutralizePlanQuestions(once, marker)
		if twice != once {
			t.Errorf("second pass changed the body; first:\n%s\nsecond:\n%s", once, twice)
		}
	})

	t.Run("no block returns body unchanged", func(t *testing.T) {
		body := "Just the issue text, no plan block.\n"
		if got := neutralizePlanQuestions(body, marker); got != body {
			t.Errorf("absent block must round-trip unchanged; got:\n%s", got)
		}
	})

	t.Run("plan block without questions is untouched", func(t *testing.T) {
		body := prependManagedSection("Issue text.\n", marker, ensureTrailingNewline("## Plan\n\n- step\n"))
		if got := neutralizePlanQuestions(body, marker); got != body {
			t.Errorf("questionless plan must round-trip unchanged; got:\n%s", got)
		}
	})
}

// TestApplyStalePlanQuestions covers the per-tick reconcile seam: the plan
// block keeps its interactive summary while the issue is parked in the plan
// prompt's own stage (input/in-process/output/questions labels) and is
// neutralised once the issue has moved on to a code label (issue #1001).
func TestApplyStalePlanQuestions(t *testing.T) {
	plan := wrapPlanQuestions("## Questions\n\n1. Q?\n\n## Plan\n", "r", 7)
	body := prependManagedSection("Issue text.\n", planSectionMarker("plan"), ensureTrailingNewline(plan))
	r := &Runner{Repo: &config.Repo{Prompts: []*config.Prompt{
		{
			Name:            "plan",
			InputLabel:      "loop/plan",
			InProcessLabel:  "loop/plan-in-process",
			OutputLabel:     "loop/plan-done",
			UpdateIssueBody: true,
		},
		{
			Name:           "code",
			InputLabel:     "loop/code",
			InProcessLabel: "loop/code-in-process",
			OutputLabel:    "loop/code-done",
		},
	}}}

	stageLabels := []string{"loop/plan", "loop/plan-in-process", "loop/plan-done"}
	for _, label := range stageLabels {
		t.Run("kept while in "+label, func(t *testing.T) {
			issue := forges.Issue{Labels: []forges.Label{{Name: label}}}
			if got := r.applyStalePlanQuestions(body, issue); got != body {
				t.Errorf("plan questions must stay actionable at %s; got:\n%s", label, got)
			}
		})
	}

	pastLabels := []string{"loop/code", "loop/code-in-process", "loop/code-done"}
	for _, label := range pastLabels {
		t.Run("neutralised once at "+label, func(t *testing.T) {
			issue := forges.Issue{Labels: []forges.Label{{Name: label}}}
			got := r.applyStalePlanQuestions(body, issue)
			if strings.Contains(got, planQuestionsSummaryMarker) {
				t.Errorf("interactive summary must be gone at %s; got:\n%s", label, got)
			}
			if !strings.Contains(got, neutralPlanQuestionsSummary) {
				t.Errorf("neutral summary must be present at %s; got:\n%s", label, got)
			}
		})
	}
}

// TestExtractManagedSection covers the marker round-trip used to snapshot
// the current plan-block before a feedback resume: prependManagedSection
// writes a section, extractManagedSection reads it back out — with leading
// and trailing newlines trimmed so the round-tripped text equals the input.
func TestExtractManagedSection(t *testing.T) {
	const marker = "agentloop:plan"

	t.Run("round trip preserves content", func(t *testing.T) {
		body := prependManagedSection("Issue text.\n", marker, ensureTrailingNewline("hello plan"))
		if got := extractManagedSection(body, marker); got != "hello plan" {
			t.Errorf("got %q, want %q", got, "hello plan")
		}
	})

	t.Run("missing marker returns empty", func(t *testing.T) {
		if got := extractManagedSection("just the issue text", marker); got != "" {
			t.Errorf("got %q, want \"\"", got)
		}
	})

	t.Run("unterminated section returns empty", func(t *testing.T) {
		if got := extractManagedSection("<!-- "+marker+" -->\nno close", marker); got != "" {
			t.Errorf("got %q, want \"\"", got)
		}
	})
}

// TestEncodeDecodePendingFeedback round-trips the JSON form persisted under
// pendingPlanFeedbackKey so the publishPlanPR follow-up can quote the exact
// comments forwarded — even though the in-memory forges.Comment slice does
// not survive the agent process boundary.
func TestEncodeDecodePendingFeedback(t *testing.T) {
	in := []forges.Comment{
		{ID: 1, Author: forges.User{Login: "alice"}, Body: "rename foo", HTMLURL: "https://example/c/1"},
		{ID: 2, Author: forges.User{Login: "bob"}, Body: "also docs"},
	}
	enc, err := encodePendingFeedback(in)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	out, err := decodePendingFeedback(enc)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(out) != 2 {
		t.Fatalf("got %d entries, want 2", len(out))
	}
	if out[0].ID != 1 || out[0].Author != "alice" || out[0].Body != "rename foo" || out[0].HTMLURL != "https://example/c/1" {
		t.Errorf("entry 0 = %+v", out[0])
	}
	if out[1].HTMLURL != "" {
		t.Errorf("missing HTMLURL should round-trip as empty; got %q", out[1].HTMLURL)
	}

	if enc, _ := encodePendingFeedback(nil); enc != "" {
		t.Errorf("empty input should encode to empty string; got %q", enc)
	}
	if out, _ := decodePendingFeedback(""); out != nil {
		t.Errorf("empty input should decode to nil; got %+v", out)
	}
}

// TestRenderPlanFeedbackComment asserts the comment body shape: it starts
// with agentloopCommentPrefix (so filterCommentsByAuthor drops it on the
// next tick and the loop does not self-trigger), embeds the AgentLoop UI
// deep-link to the plan-diff page, and renders one compact reference line per
// addressed feedback comment with a clickable link back to the source when
// HTMLURL is known. The comment bodies must not be re-quoted.
func TestRenderPlanFeedbackComment(t *testing.T) {
	body := renderPlanFeedbackComment("demo", 7, []pendingFeedbackComment{
		{ID: 100, Author: "alice", Body: "first feedback line\nsecond line", HTMLURL: "https://example/issuecomment/100"},
		{ID: 101, Author: "bob", Body: "later feedback"},
	})
	if !strings.HasPrefix(body, agentloopCommentPrefix) {
		t.Errorf("body must start with %q so it self-filters on the next tick; got:\n%s", agentloopCommentPrefix, body)
	}
	for _, want := range []string{
		uiLinkBaseURL + "/issues/demo/7/plan-diff",
		"### Feedback addressed",
		"- @alice ([comment 100](https://example/issuecomment/100))",
		"- @bob (comment 101)",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q; got:\n%s", want, body)
		}
	}
	// The whole point of the change: the addressed comment bodies are
	// referenced, not re-quoted, so their text never appears in the note.
	for _, unwanted := range []string{
		"first feedback line",
		"second line",
		"later feedback",
		">",
	} {
		if strings.Contains(body, unwanted) {
			t.Errorf("body should not re-quote feedback; found %q in:\n%s", unwanted, body)
		}
	}
}

// TestPublishPlanPRPostsFeedbackComment: when pollPRFeedbackOne persisted
// pending feedback + the prev plan, a successful publishPlanPR follows the
// body write with a CreateComment that references the feedback and clears the
// pending keys.
func TestPublishPlanPRPostsFeedbackComment(t *testing.T) {
	f := newFake()
	const old = "<!-- agentloop:plan -->\nold plan body\n<!-- /agentloop:plan -->"
	f.add(1, "guettli", "open", "loop/plan-in-process")
	f.issues[1].Body = old
	r := newRunner(t, f, "")

	st := r.store(1)
	enc, err := encodePendingFeedback([]forges.Comment{
		{ID: 42, Author: forges.User{Login: "guettli"}, Body: "address the empty case"},
	})
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if err := st.Set(pendingPlanFeedbackKey, enc); err != nil {
		t.Fatal(err)
	}
	if err := st.Set(pendingPlanPrevKey, "old plan body"); err != nil {
		t.Fatal(err)
	}

	p := planPrompt()
	p.UpdateIssueBody = true
	if _, err := r.publishPlanPR(context.Background(), p, *f.issues[1], "new plan body"); err != nil {
		t.Fatalf("publishPlanPR: %v", err)
	}

	if len(f.comments[1]) != 1 {
		t.Fatalf("expected 1 follow-up comment; got %d: %v", len(f.comments[1]), f.comments[1])
	}
	got := f.comments[1][0]
	for _, want := range []string{
		"agentloop: revised the plan",
		"- @guettli (comment 42)",
		"plan-diff",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("comment missing %q; got:\n%s", want, got)
		}
	}
	if strings.Contains(got, "address the empty case") {
		t.Errorf("comment should not re-quote the feedback body; got:\n%s", got)
	}
	if _, ok, _ := st.Get(pendingPlanFeedbackKey); ok {
		t.Errorf("pendingPlanFeedbackKey should be wiped after posting")
	}
	if _, ok, _ := st.Get(pendingPlanPrevKey); ok {
		t.Errorf("pendingPlanPrevKey should be wiped after posting")
	}
}

// TestPublishPlanPRLeavesBodyWhenTextEmpty is the issue #576 guardrail: a
// plan run that produces no usable text (e.g. the parser dropped every chunk
// as agy "[Task Update]" narration) must not overwrite an existing plan
// block with an empty one. The body is left untouched and no comment is
// posted so the previous plan stays visible until a retry succeeds.
func TestPublishPlanPRLeavesBodyWhenTextEmpty(t *testing.T) {
	f := newFake()
	const original = "<!-- agentloop:plan -->\noriginal plan body\n<!-- /agentloop:plan -->"
	f.add(1, "guettli", "open", "loop/plan-in-process")
	f.issues[1].Body = original
	r := newRunner(t, f, "")

	st := r.store(1)
	enc, _ := encodePendingFeedback([]forges.Comment{
		{ID: 9, Author: forges.User{Login: "guettli"}, Body: "tweak it"},
	})
	if err := st.Set(pendingPlanFeedbackKey, enc); err != nil {
		t.Fatal(err)
	}
	if err := st.Set(pendingPlanPrevKey, "original plan body"); err != nil {
		t.Fatal(err)
	}

	p := planPrompt()
	p.UpdateIssueBody = true
	if _, err := r.publishPlanPR(context.Background(), p, *f.issues[1], "   \n\t  "); err != nil {
		t.Fatalf("publishPlanPR: %v", err)
	}
	if f.issues[1].Body != original {
		t.Errorf("body was overwritten with empty plan; got:\n%s", f.issues[1].Body)
	}
	if got := f.bodyUpdates[1]; got != 0 {
		t.Errorf("UpdateIssueBody called %d times, want 0 for empty plan", got)
	}
	if got := len(f.comments[1]); got != 0 {
		t.Errorf("expected 0 comments for empty plan; got %d: %v", got, f.comments[1])
	}
	// Empty-text guard returns before maybePostPlanFeedbackComment, so the
	// pending keys are intentionally kept — a follow-up successful plan run
	// will still announce that feedback once it produces a real plan.
	if _, ok, _ := st.Get(pendingPlanFeedbackKey); !ok {
		t.Errorf("pendingPlanFeedbackKey should be retained when text was empty")
	}
}

// TestPublishPlanPRWrapsQuestions: a plan with a "## Questions" section is
// written into the managed block wrapped in a <details> block that
// deep-links to the AgentLoop UI, so the forge-rendered issue body
// collapses the questions and offers the inline answer form (issue #887).
func TestPublishPlanPRWrapsQuestions(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")

	p := planPrompt()
	p.UpdateIssueBody = true
	planText := "## Questions\n\n1. What now?\n\n## Plan\n\n- do X\n"
	if _, err := r.publishPlanPR(context.Background(), p, *f.issues[1], planText); err != nil {
		t.Fatalf("publishPlanPR: %v", err)
	}
	body := f.issues[1].Body
	for _, want := range []string{
		"<!-- agentloop:plan -->",
		"<details>",
		"<summary>🤔",
		uiLinkBaseURL + "/issues/r/1#questions",
		"## Questions",
		"1. What now?",
		"</details>",
		"## Plan",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("issue body missing %q; got:\n%s", want, body)
		}
	}
}

// TestPublishPlanPRSkipsCommentWithoutPendingMeta: a plain plan run with no
// pending-feedback meta (the first-ever plan, or a re-trigger that was not
// driven by user feedback) updates the body but does NOT post a follow-up
// comment.
func TestPublishPlanPRSkipsCommentWithoutPendingMeta(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")

	p := planPrompt()
	p.UpdateIssueBody = true
	if _, err := r.publishPlanPR(context.Background(), p, *f.issues[1], "first plan"); err != nil {
		t.Fatalf("publishPlanPR: %v", err)
	}
	if got := len(f.comments[1]); got != 0 {
		t.Errorf("expected 0 comments without pending meta; got %d: %v", got, f.comments[1])
	}
}

// TestPublishPlanPRSkipsCommentWhenPlanUnchanged: a re-emitted plan that
// is byte-equal to the pre-resume plan has nothing useful to announce, so
// no comment is posted — but the pending keys are still wiped so a later
// distinct feedback round starts clean.
func TestPublishPlanPRSkipsCommentWhenPlanUnchanged(t *testing.T) {
	f := newFake()
	const same = "plan stayed the same"
	f.add(1, "guettli", "open", "loop/plan-in-process")
	f.issues[1].Body = "<!-- agentloop:plan -->\n" + same + "\n<!-- /agentloop:plan -->"
	r := newRunner(t, f, "")

	st := r.store(1)
	enc, _ := encodePendingFeedback([]forges.Comment{
		{ID: 1, Author: forges.User{Login: "guettli"}, Body: "no actual change needed"},
	})
	if err := st.Set(pendingPlanFeedbackKey, enc); err != nil {
		t.Fatal(err)
	}
	if err := st.Set(pendingPlanPrevKey, same); err != nil {
		t.Fatal(err)
	}

	p := planPrompt()
	p.UpdateIssueBody = true
	if _, err := r.publishPlanPR(context.Background(), p, *f.issues[1], same); err != nil {
		t.Fatalf("publishPlanPR: %v", err)
	}

	if got := len(f.comments[1]); got != 0 {
		t.Errorf("unchanged plan must not post a comment; got %d: %v", got, f.comments[1])
	}
	if _, ok, _ := st.Get(pendingPlanFeedbackKey); ok {
		t.Errorf("pendingPlanFeedbackKey should still be wiped")
	}
	if _, ok, _ := st.Get(pendingPlanPrevKey); ok {
		t.Errorf("pendingPlanPrevKey should still be wiped")
	}
}

// TestPublishPlanPRSnapshotsPrevPlan: the plan-diff Web UI page needs a
// stable "previous plan" snapshot that survives long after the transient
// pendingPlanPrevKey is wiped. publishPlanPR persists the immediately-
// prior plan body under planPrevBodyKey each time the plan actually
// changes; the first-ever plan writes no snapshot (nothing to diff), an
// unchanged re-run leaves any existing snapshot alone, and a second
// distinct revision overwrites the snapshot with the plan that just got
// replaced. Issue #593.
func TestPublishPlanPRSnapshotsPrevPlan(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	st := r.store(1)

	p := planPrompt()
	p.UpdateIssueBody = true

	// First-ever plan: no prior revision exists, so no snapshot is written.
	if _, err := r.publishPlanPR(context.Background(), p, *f.issues[1], "plan v1"); err != nil {
		t.Fatalf("publishPlanPR v1: %v", err)
	}
	if _, ok, _ := st.Get(planPrevBodyKey); ok {
		t.Errorf("planPrevBodyKey should be absent after the first plan")
	}

	// Second, distinct plan: the previous "plan v1" is snapshotted.
	if _, err := r.publishPlanPR(context.Background(), p, *f.issues[1], "plan v2"); err != nil {
		t.Fatalf("publishPlanPR v2: %v", err)
	}
	if got, ok, _ := st.Get(planPrevBodyKey); !ok || got != "plan v1" {
		t.Errorf("planPrevBodyKey = %q ok=%v, want %q true", got, ok, "plan v1")
	}

	// Unchanged re-run: nothing new to diff, snapshot is untouched.
	if _, err := r.publishPlanPR(context.Background(), p, *f.issues[1], "plan v2"); err != nil {
		t.Fatalf("publishPlanPR v2 re-run: %v", err)
	}
	if got, _, _ := st.Get(planPrevBodyKey); got != "plan v1" {
		t.Errorf("planPrevBodyKey after unchanged re-run = %q, want %q", got, "plan v1")
	}

	// Third distinct revision: the snapshot advances to the just-replaced
	// plan (only the immediately-prior version is kept).
	if _, err := r.publishPlanPR(context.Background(), p, *f.issues[1], "plan v3"); err != nil {
		t.Fatalf("publishPlanPR v3: %v", err)
	}
	if got, _, _ := st.Get(planPrevBodyKey); got != "plan v2" {
		t.Errorf("planPrevBodyKey after v3 = %q, want %q", got, "plan v2")
	}
}

// TestHasOpenQuestions is the label-decision truth table: a plan body with
// a "## Questions" heading followed by ≥1 numbered item is treated as
// "waiting for the reviewer's answers", a bare heading with no items counts
// as "resolved" (mirroring extractQuestions in
// frontend/src/lib/questions.ts), and the already-wrapped <details> form
// stays detected so the flag stays consistent across re-emits.
func TestHasOpenQuestions(t *testing.T) {
	cases := []struct {
		name string
		text string
		want bool
	}{
		{"no heading", "## Plan\n\n- do X\n", false},
		{"heading only", "## Questions\n\nno list here\n\n## Plan\n", false},
		{"heading and one item", "## Questions\n\n1. What now?\n\n## Plan\n", true},
		{"heading and multiple items", "## Questions\n\n1. Q1?\n2. Q2?\n", true},
		{"heading terminated by H1 before any item", "## Questions\n\nno list yet\n\n# End\n\n1. late\n", false},
		{
			"already wrapped in <details>",
			"<details>\n<summary>keep me</summary>\n\n## Questions\n\n1. Q?\n\n</details>\n\n## Plan\n",
			true,
		},
		{
			"exact wrapPlanQuestions output round-trips",
			wrapPlanQuestions("## Questions\n\n1. Q?\n\n## Plan\n", "r", 1),
			true,
		},
		{"empty text", "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := hasOpenQuestions(c.text); got != c.want {
				t.Errorf("hasOpenQuestions(%q) = %v, want %v", c.text, got, c.want)
			}
		})
	}
}

// TestPublishPlanPRChoosesQuestionsLabel is the label-decision seam
// (issue #899): a body with an open "## Questions" list lands the caller
// on p.QuestionsLabel, a body without one lands it on p.OutputLabel, and
// an empty text returns "" so the caller can leave the label alone.
func TestPublishPlanPRChoosesQuestionsLabel(t *testing.T) {
	t.Run("body with open questions returns QuestionsLabel", func(t *testing.T) {
		f := newFake()
		f.add(1, "guettli", "open", "loop/plan-in-process")
		r := newRunner(t, f, "")

		p := planPrompt()
		p.UpdateIssueBody = true
		p.QuestionsLabel = "loop/plan-questions"

		got, err := r.publishPlanPR(context.Background(), p, *f.issues[1],
			"## Questions\n\n1. What now?\n\n## Plan\n\n- do X\n")
		if err != nil {
			t.Fatalf("publishPlanPR: %v", err)
		}
		if got != p.QuestionsLabel {
			t.Errorf("got %q, want %q", got, p.QuestionsLabel)
		}
	})

	t.Run("body without questions returns OutputLabel", func(t *testing.T) {
		f := newFake()
		f.add(1, "guettli", "open", "loop/plan-in-process")
		r := newRunner(t, f, "")

		p := planPrompt()
		p.UpdateIssueBody = true
		p.QuestionsLabel = "loop/plan-questions"

		got, err := r.publishPlanPR(context.Background(), p, *f.issues[1],
			"## Plan\n\n- do X\n")
		if err != nil {
			t.Fatalf("publishPlanPR: %v", err)
		}
		if got != p.OutputLabel {
			t.Errorf("got %q, want %q", got, p.OutputLabel)
		}
	})

	t.Run("questions with resolved list returns OutputLabel", func(t *testing.T) {
		// A bare heading with no numbered items means the agent has folded
		// every answer into the plan — this is exactly how the plan agent
		// flips the issue back to "ready to code".
		f := newFake()
		f.add(1, "guettli", "open", "loop/plan-in-process")
		r := newRunner(t, f, "")

		p := planPrompt()
		p.UpdateIssueBody = true
		p.QuestionsLabel = "loop/plan-questions"

		got, err := r.publishPlanPR(context.Background(), p, *f.issues[1],
			"## Questions\n\nnone anymore\n\n## Plan\n\n- do X\n")
		if err != nil {
			t.Fatalf("publishPlanPR: %v", err)
		}
		if got != p.OutputLabel {
			t.Errorf("got %q, want %q", got, p.OutputLabel)
		}
	})

	t.Run("empty text returns empty target", func(t *testing.T) {
		f := newFake()
		f.add(1, "guettli", "open", "loop/plan-in-process")
		r := newRunner(t, f, "")

		p := planPrompt()
		p.UpdateIssueBody = true
		p.QuestionsLabel = "loop/plan-questions"

		got, err := r.publishPlanPR(context.Background(), p, *f.issues[1], "  \n\t  ")
		if err != nil {
			t.Fatalf("publishPlanPR: %v", err)
		}
		if got != "" {
			t.Errorf("empty text should return empty target; got %q", got)
		}
	})

	t.Run("empty QuestionsLabel keeps today's OutputLabel behaviour", func(t *testing.T) {
		f := newFake()
		f.add(1, "guettli", "open", "loop/plan-in-process")
		r := newRunner(t, f, "")

		p := planPrompt()
		p.UpdateIssueBody = true
		// QuestionsLabel left empty on purpose — pre-#899 behaviour.

		got, err := r.publishPlanPR(context.Background(), p, *f.issues[1],
			"## Questions\n\n1. Still open?\n\n## Plan\n")
		if err != nil {
			t.Fatalf("publishPlanPR: %v", err)
		}
		if got != p.OutputLabel {
			t.Errorf("got %q, want %q (empty QuestionsLabel must not divert)", got, p.OutputLabel)
		}
	})
}

// --- issue #1413: a plan run must produce a plan ---

// successOutputJSON is successOutput for a final message that needs real JSON
// escaping. successOutput interpolates text verbatim, which a payload with
// newlines or quotes — every leaked-tool-call sample — would break.
func successOutputJSON(t *testing.T, text string) string {
	t.Helper()
	b, err := json.Marshal(text)
	if err != nil {
		t.Fatalf("marshal final message: %v", err)
	}
	return `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":` +
		string(b) + `}}}}
{"jsonrpc":"2.0","id":"1","result":{"stopReason":"end_turn"}}
`
}

// stageFinishedRun writes a stale lock plus one finished run whose output.json
// is out, so finishOne processes it as a just-completed agent run.
func stageFinishedRun(t *testing.T, r *Runner, n int, out string) {
	t.Helper()
	if err := lock.Write(r.lockPath(n), lock.Info{PID: 4000000, Match: "node"}); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(n).CreateRun(now())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestFinishRejectsLeakedToolMarkupPlan is the #1413 regression test: the model
// emitted its tool-call framing as prose, so the run "succeeded" with that
// framing as its final message. It must escalate — not publish the markup into
// the issue body and advance to loop/plan-done.
func TestFinishRejectsLeakedToolMarkupPlan(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	r.stats = newTickStats()
	p := planPrompt()
	p.UpdateIssueBody = true

	stageFinishedRun(t, r, 1, successOutputJSON(t, leakSample))

	if err := r.finishOne(context.Background(), p, *f.issues[1]); err != nil {
		t.Fatalf("finishOne: %v", err)
	}

	got := labelsOf(f, 1)
	if !contains(got, SupervisorLabel) {
		t.Fatalf("a rejected plan must escalate, labels = %v", got)
	}
	if contains(got, "loop/plan-done") {
		t.Fatalf("a rejected plan must not reach loop/plan-done, labels = %v", got)
	}
	if strings.Contains(f.issues[1].Body, "<!-- "+planSectionMarker(p.Name)+" -->") {
		t.Fatalf("a rejected plan must publish no managed block, body = %q", f.issues[1].Body)
	}
	if len(f.comments[1]) == 0 {
		t.Fatal("expected an escalation comment naming the defect")
	}
	note := f.comments[1][len(f.comments[1])-1]
	for _, want := range []string{"leaked raw tool-call markup", "<parameter=", "was not advanced"} {
		if !strings.Contains(note, want) {
			t.Errorf("escalation comment is missing %q:\n%s", want, note)
		}
	}
	if r.stats.finishedFail != 1 {
		t.Errorf("finishedFail = %d, want 1", r.stats.finishedFail)
	}
}

// TestFinishRejectsEmptyPlan covers the second hole #1413 names: a run that
// reported output tokens but no final message was "successful", finishOne's
// `case res.Text != ""` skipped postResult entirely, and the issue reached
// loop/plan-done with no plan block at all.
func TestFinishRejectsEmptyPlan(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	r.stats = newTickStats()
	p := planPrompt()
	p.UpdateIssueBody = true

	// A terminal result with output tokens but no assistant message: res.Success
	// is true (see ParseResult), res.Text is "".
	stageFinishedRun(t, r, 1,
		`{"jsonrpc":"2.0","id":"1","result":{"stopReason":"end_turn","usage":{"outputTokens":5}}}`+"\n")

	if err := r.finishOne(context.Background(), p, *f.issues[1]); err != nil {
		t.Fatalf("finishOne: %v", err)
	}

	got := labelsOf(f, 1)
	if !contains(got, SupervisorLabel) {
		t.Fatalf("an empty plan must escalate, labels = %v", got)
	}
	if contains(got, "loop/plan-done") {
		t.Fatalf("an empty plan must not reach loop/plan-done, labels = %v", got)
	}
	if len(f.comments[1]) == 0 || !strings.Contains(f.comments[1][len(f.comments[1])-1], "was empty") {
		t.Errorf("escalation comment should say the final message was empty, got %v", f.comments[1])
	}
}

// TestFinishPublishesNormalPlan is the regression guard for the two tests above:
// an ordinary plan still publishes and still reaches loop/plan-done.
func TestFinishPublishesNormalPlan(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	r.stats = newTickStats()
	p := planPrompt()
	p.UpdateIssueBody = true

	stageFinishedRun(t, r, 1, successOutputJSON(t,
		"## Plan\n\n1. Add the guard.\n2. Test it.\n"))

	if err := r.finishOne(context.Background(), p, *f.issues[1]); err != nil {
		t.Fatalf("finishOne: %v", err)
	}

	got := labelsOf(f, 1)
	if !contains(got, "loop/plan-done") {
		t.Fatalf("a normal plan must reach loop/plan-done, labels = %v", got)
	}
	if contains(got, SupervisorLabel) {
		t.Fatalf("a normal plan must not escalate, labels = %v", got)
	}
	if !strings.Contains(f.issues[1].Body, "1. Add the guard.") {
		t.Errorf("plan was not published into the issue body: %q", f.issues[1].Body)
	}
}

// TestFinishRejectsLeakedToolMarkupNonPlan covers the comment-style sink: a
// review whose final message is leaked framing escalates instead of being
// posted, while one that is legitimately just a code block is unaffected (rule 3
// of planTextDefect is plan-only).
func TestFinishRejectsLeakedToolMarkupNonPlan(t *testing.T) {
	t.Run("leaked markup escalates", func(t *testing.T) {
		f := newFake()
		f.add(1, "guettli", "open", "loop/review-in-process")
		r := newRunner(t, f, "")
		r.stats = newTickStats()

		stageFinishedRun(t, r, 1, successOutputJSON(t, leakSample))

		if err := r.finishOne(context.Background(), reviewPrompt(), *f.issues[1]); err != nil {
			t.Fatalf("finishOne: %v", err)
		}
		got := labelsOf(f, 1)
		if !contains(got, SupervisorLabel) {
			t.Fatalf("a rejected review must escalate, labels = %v", got)
		}
		if contains(got, "loop/review-done") {
			t.Fatalf("a rejected review must not reach loop/review-done, labels = %v", got)
		}
		if len(f.comments[1]) == 0 || strings.Contains(f.comments[1][0], "</tool_call>\n\n<sub>") {
			t.Errorf("the leaked markup must not be posted as the review result, got %v", f.comments[1])
		}
	})

	t.Run("a code-block-only reply is unaffected", func(t *testing.T) {
		f := newFake()
		f.add(1, "guettli", "open", "loop/review-in-process")
		r := newRunner(t, f, "")
		r.stats = newTickStats()

		stageFinishedRun(t, r, 1, successOutputJSON(t, "```go\nfunc main() {}\n```"))

		if err := r.finishOne(context.Background(), reviewPrompt(), *f.issues[1]); err != nil {
			t.Fatalf("finishOne: %v", err)
		}
		got := labelsOf(f, 1)
		if !contains(got, "loop/review-done") {
			t.Fatalf("a code-only review must still finish, labels = %v", got)
		}
		if contains(got, SupervisorLabel) {
			t.Fatalf("a code-only review must not escalate, labels = %v", got)
		}
	})
}
