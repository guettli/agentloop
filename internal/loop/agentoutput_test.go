package loop

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/lock"
)

// leakSample is a trimmed stand-in for the #1405 payload: the model emitted the
// framing it was supposed to wrap a tool call in as prose, so it became the
// run's final message and was published as the plan.
const leakSample = `I'll read the file first.

<parameter=file_path>internal/loop/plan.go</parameter>
<parameter=offset>100</parameter>
</tool_call>
`

// selfReferenceSample is a trimmed copy of issue #1413's own markup-quoting
// prose. Every future issue, plan or review that discusses this detector reads
// like this, so it must publish normally — ignoring code spans is load-bearing,
// not cosmetic.
const selfReferenceSample = "## Root cause\n" +
	"\n" +
	"`ParseResult` keeps whatever text followed the last `tool_call` update as\n" +
	"`Result.Text`. When the model emits its tool-call framing *as prose*, that\n" +
	"framing becomes `res.Text` and the run looks successful.\n" +
	"\n" +
	"Token list (literal, case-insensitive): `</tool_call>`, `<tool_call>`,\n" +
	"`</function>`, `<function=`, `<parameter=`, `</parameter>`, `<invoke name=`.\n" +
	"\n" +
	"The leaked block looked like this:\n" +
	"\n" +
	"```text\n" +
	"<parameter=file_path>internal/loop/plan.go</parameter>\n" +
	"</tool_call>\n" +
	"```\n" +
	"\n" +
	"Deliberately not matched: bare pseudo-tags like `<Read>` — too close to\n" +
	"legitimate HTML to be safe.\n"

// TestPlanTextDefect pins the two checks a plan must pass (issue #1413):
// non-empty, and no leaked tool-call markup. There is deliberately no
// minimum-substance floor, and text that merely *discusses* the markup is fine.
func TestPlanTextDefect(t *testing.T) {
	tests := []struct {
		name     string
		text     string
		wantWhy  string // substring the reason must contain; "" = accepted
		wantToks string // token the reason must name, when rejected for a leak
	}{
		{
			name:     "leaked markup (the #1405 shape)",
			text:     leakSample,
			wantWhy:  "leaked raw tool-call markup",
			wantToks: "<parameter=",
		},
		{
			name:    "empty",
			text:    "",
			wantWhy: "was empty",
		},
		{
			name:    "whitespace only",
			text:    "  \n\t\n ",
			wantWhy: "was empty",
		},
		{
			name: "a normal plan with a questions list",
			text: "## Plan\n\n1. Add the guard to finishOne.\n2. Test it.\n\n" +
				"## Questions\n\n1. Escalate immediately or retry once?\n",
		},
		{
			name: "self-reference: prose that discusses the markup",
			text: selfReferenceSample,
		},
		{
			name:    "a leak wholly inside a fence, no prose around it",
			text:    "```\n<parameter=file_path>x.go</parameter>\n</tool_call>\n```\n",
			wantWhy: "no plan text",
		},
		{
			name:    "HTML comments only",
			text:    "<!-- agentloop:plan -->\n<!-- nothing else -->\n",
			wantWhy: "no plan text",
		},
		{
			name: "a terse one-line plan",
			text: "Rename the flag; no other changes.",
		},
		{
			name:     "closing tool_call tag alone",
			text:     "Done.\n</tool_call>",
			wantWhy:  "leaked raw tool-call markup",
			wantToks: "</tool_call>",
		},
		{
			name:     "uppercase token",
			text:     "Done.\n</TOOL_CALL>",
			wantWhy:  "leaked raw tool-call markup",
			wantToks: "</tool_call>",
		},
		{
			name:     "invoke wrapper",
			text:     "<invoke name=\"Read\">\n<parameter name=\"file_path\">x</parameter>\n</invoke>",
			wantWhy:  "leaked raw tool-call markup",
			wantToks: "<invoke name=",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := planTextDefect(tt.text)
			if tt.wantWhy == "" {
				if got != "" {
					t.Fatalf("planTextDefect = %q, want accepted", got)
				}
				return
			}
			if !strings.Contains(got, tt.wantWhy) {
				t.Fatalf("planTextDefect = %q, want it to contain %q", got, tt.wantWhy)
			}
			if tt.wantToks != "" && !strings.Contains(got, tt.wantToks) {
				t.Errorf("reason %q does not name the token %q", got, tt.wantToks)
			}
		})
	}
}

// TestLeakedToolMarkup covers the detector on its own: which token it names and
// which text it deliberately leaves alone.
func TestLeakedToolMarkup(t *testing.T) {
	tests := []struct {
		name string
		text string
		want string
	}{
		{"clean prose", "The review found two bugs; both are fixed.", ""},
		{"empty", "", ""},
		{"inside inline backticks", "Guard against `</tool_call>` in the output.", ""},
		{"inside a double-backtick span", "Guard against ``<parameter=x>`` leaks.", ""},
		{"inside a fence", "Example:\n\n```\n</tool_call>\n```\n\nThat is all.", ""},
		{"inside a tilde fence", "Example:\n\n~~~\n</function>\n~~~\n\nDone.", ""},
		{"inside an indented fence", "Example:\n\n   ```text\n   </invoke>\n   ```\n\nDone.", ""},
		{"inside an HTML comment", "<!-- </tool_call> -->\nAll good.", ""},
		{"bare pseudo-tag is not matched", "I called <Read> on the file.", ""},
		// The bare "<invoke"/"<parameter" openers are ordinary prose mid-line:
		// Java generics and C#/TS type arguments both produce them. Matching
		// them anywhere escalated a perfectly good final message, so they are
		// anchored to the start of a line — where a leak writes them and a type
		// argument never appears.
		{"generics mid-line are not a leak", "Takes a List<Parameter> and a Map<string, Invoke>.", ""},
		{"generics on their own line are not a leak", "Signature:\n  List<Parameter> xs\n", ""},
		{"earliest token wins", "x </function> y </tool_call> z", "</function>"},
		{"longest token at the same offset wins", "<parameter=file_path>x", "<parameter="},
		{"bare parameter tag", "<parameter name=\"x\">y", "<parameter"},
		{"leak after a closed fence", "```\ncode\n```\n</tool_call>", "</tool_call>"},
		{
			// A legitimate code-only reply (a review that answers with a patch)
			// must survive: only planTextDefect's rule 3 rejects fence-only text,
			// and that rule is plan-only.
			name: "fence-only reply",
			text: "```go\nfunc main() {}\n```",
			want: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := leakedToolMarkup(tt.text); got != tt.want {
				t.Errorf("leakedToolMarkup(%q) = %q, want %q", tt.text, got, tt.want)
			}
		})
	}
}

// TestStoredOutputDefectPromptKinds pins the one behavioural difference between
// prompt kinds: the plan's output replaces the issue description, so an empty or
// fence-only message is a defect; for every other prompt only a leak is.
func TestStoredOutputDefectPromptKinds(t *testing.T) {
	plan := &config.Prompt{Name: "plan", UpdateIssueBody: true}
	review := &config.Prompt{Name: "review", ReviewsPR: true}

	if got := storedOutputDefect(plan, ""); got == "" {
		t.Error("an empty plan must be rejected")
	}
	if got := storedOutputDefect(review, ""); got != "" {
		t.Errorf("an empty non-plan message is not this guard's business, got %q", got)
	}
	if got := storedOutputDefect(plan, "```go\nx := 1\n```"); got == "" {
		t.Error("a plan that is nothing but a code block must be rejected")
	}
	if got := storedOutputDefect(review, "```go\nx := 1\n```"); got != "" {
		t.Errorf("a code-only review reply must be accepted, got %q", got)
	}
	if got := storedOutputDefect(review, leakSample); got == "" {
		t.Error("a review whose text leaks tool-call markup must be rejected")
	}
	if got := storedOutputDefect(plan, selfReferenceSample); got != "" {
		t.Errorf("a plan discussing the markup must be accepted, got %q", got)
	}
}

// TestOutputRejectedNote checks the escalation comment carries the three things
// a human needs: the defect, the fact that nothing was published and the label
// did not move, and a bounded quote of the rejected text.
func TestOutputRejectedNote(t *testing.T) {
	plan := &config.Prompt{Name: "plan", UpdateIssueBody: true}
	why := planTextDefect(leakSample)
	note := outputRejectedNote(plan, why, leakSample)

	for _, want := range []string{
		"plan run's final message was rejected",
		"leaked raw tool-call markup",
		"was not advanced",
		"previously stored plan block",
		"    </tool_call>", // quoted as an indented block, not a fence
	} {
		if !strings.Contains(note, want) {
			t.Errorf("note is missing %q:\n%s", want, note)
		}
	}

	// A long leak is truncated so it cannot bury the comment, and the quote
	// stays an indented block so a fence inside it cannot escape.
	long := strings.Repeat("</tool_call> ", 200)
	got := outputRejectedNote(plan, planTextDefect(long), long)
	if !strings.Contains(got, "(truncated)") {
		t.Errorf("a %d-char leak was not truncated:\n%s", len(long), got)
	}
	for _, line := range strings.Split(strings.TrimSuffix(got[strings.Index(got, "The rejected text:"):], "\n"), "\n")[2:] {
		if line != "" && !strings.HasPrefix(line, "    ") {
			t.Errorf("quoted line is not indented: %q", line)
		}
	}
}

// --- issue #1413: the non-finishOne artifact sinks ---

// TestMentionReplyRejectsLeakedMarkup proves a mention answer whose final
// message is leaked tool-call framing is not posted as agentloop's reply: the
// lock is released, the pending payload cleared (so the bounded retry in
// scanMentions applies unchanged), and the rejection is logged with its reason.
func TestMentionReplyRejectsLeakedMarkup(t *testing.T) {
	f := newFake()
	f.add(7, "guettli", "open")
	r := newRunner(t, f, "")
	logs := captureLog(t)

	if err := lock.Write(r.answerLockPath(7), lock.Info{PID: 4000000}); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(7).CreateRun(now())
	if err != nil {
		t.Fatal(err)
	}
	out := successOutputJSON(t, leakSample)
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.store(7).Set(pendingMentionKey, `{"comment_id":1,"asker":"guettli"}`); err != nil {
		t.Fatal(err)
	}

	if err := r.finalizeAnswerRun(context.Background(), 7); err != nil {
		t.Fatalf("finalizeAnswerRun: %v", err)
	}

	if len(f.comments[7]) != 0 {
		t.Fatalf("leaked markup must not be posted as an answer, got %v", f.comments[7])
	}
	if _, ok, _ := lock.Read(r.answerLockPath(7)); ok {
		t.Error("the answer lock should be released so the next tick can retry")
	}
	if _, ok, _ := r.store(7).Get(pendingMentionKey); ok {
		t.Error("the pending-mention payload should be cleared")
	}
	if s := logs.String(); !strings.Contains(s, "mention reply rejected") ||
		!strings.Contains(s, "leaked raw tool-call markup") {
		t.Errorf("expected a logged rejection naming the reason, got %q", s)
	}
}

// TestMentionReplyPostsCleanAnswer is the regression guard for the test above: a
// normal answer is still posted.
func TestMentionReplyPostsCleanAnswer(t *testing.T) {
	f := newFake()
	f.add(7, "guettli", "open")
	r := newRunner(t, f, "")

	if err := lock.Write(r.answerLockPath(7), lock.Info{PID: 4000000}); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(7).CreateRun(now())
	if err != nil {
		t.Fatal(err)
	}
	out := successOutputJSON(t, "The flag lives in config.go; see `--worker-binary`.")
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := r.finalizeAnswerRun(context.Background(), 7); err != nil {
		t.Fatalf("finalizeAnswerRun: %v", err)
	}
	if len(f.comments[7]) != 1 || !strings.Contains(f.comments[7][0], "config.go") {
		t.Fatalf("a clean answer must still be posted, got %v", f.comments[7])
	}
}

// TestRepoChatRejectsLeakedMarkup proves a repo-chat reply that leaks tool-call
// framing lands as a system note naming the defect — not as an agent message
// carrying raw markup, and not as silence.
func TestRepoChatRejectsLeakedMarkup(t *testing.T) {
	f := newFake()
	r := newRunner(t, f, "")
	r.Repo.Config.Chat.Enabled = true
	logs := captureLog(t)

	note, _ := finalizeFailedRepoChat(t, r, "chat-leak", successOutputJSON(t, leakSample), "")

	if !strings.Contains(note, "rejected") || !strings.Contains(note, "leaked raw tool-call markup") {
		t.Fatalf("system note = %q; want it to say the reply was rejected as malformed", note)
	}
	if !strings.Contains(note, "`<parameter=`") {
		t.Errorf("the note should name the matched token, got %q", note)
	}
	if s := logs.String(); !strings.Contains(s, "repo chat: reply rejected") {
		t.Errorf("expected a logged rejection, got %q", s)
	}
}

// TestRepoRouteRejectsLeakedJustification proves a repo-move proposal whose
// justification is leaked framing is not posted: the justification IS what the
// author is asked to confirm. The issue is marked checked so detection does not
// loop, and a system comment says no move was proposed.
func TestRepoRouteRejectsLeakedJustification(t *testing.T) {
	f := newFake()
	f.add(4, "guettli", "open")
	r := newRunner(t, f, "")
	logs := captureLog(t)

	pending := repoRoutePending{Candidates: []routingCandidate{
		{Name: "api", RepoURL: "https://github.com/o/api", Domain: "github.com", Owner: "o", Repo: "api"},
	}}
	enc, err := json.Marshal(pending)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.store(4).Set(repoRoutePendingKey, string(enc)); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(4).CreateRun(now())
	if err != nil {
		t.Fatal(err)
	}
	out := successOutputJSON(t, leakSample+"\n<!-- loop-route: move-1 -->")
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := lock.Write(r.repoRouteLockPath(4), lock.Info{PID: 4000000}); err != nil {
		t.Fatal(err)
	}

	if err := r.finalizeRepoRoutingRun(context.Background(), 4); err != nil {
		t.Fatalf("finalizeRepoRoutingRun: %v", err)
	}

	if contains(labelsOf(f, 4), RepoMoveProposedLabel) {
		t.Fatalf("no move must be proposed, labels = %v", labelsOf(f, 4))
	}
	if v, ok, _ := r.store(4).Get(repoRouteCheckedKey); !ok || v != "1" {
		t.Errorf("repoRouteCheckedKey = (%q, %v), want (\"1\", true) so detection does not loop", v, ok)
	}
	if _, ok, _ := r.store(4).Get(repoRouteProposalKey); ok {
		t.Error("no proposal must be stored")
	}
	if len(f.comments[4]) != 1 || !strings.Contains(f.comments[4][0], "malformed output") {
		t.Fatalf("expected one system comment saying no move was proposed, got %v", f.comments[4])
	}
	if s := logs.String(); !strings.Contains(s, "repo-route proposal rejected") {
		t.Errorf("expected a logged rejection, got %q", s)
	}
}
