package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// successStream mirrors real acpx 0.10.0 / claude-agent-acp 0.36.1 output:
// session/update params carry {sessionId, update:{sessionUpdate, content}},
// and non-text updates (usage_update, available_commands_update) are interleaved
// and must be ignored.
const successStream = `{"jsonrpc":"2.0","id":"req-1","method":"session/prompt","params":{"sessionId":"s1"}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"available_commands_update","availableCommands":[{"name":"x"}]}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"usage_update","used":22524,"size":200000}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Hello "}}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"world"}}}}
{"jsonrpc":"2.0","id":"req-1","result":{"stopReason":"end_turn"}}
`

func TestParseResultSuccess(t *testing.T) {
	r := ParseResult([]byte(successStream))
	if !r.Success {
		t.Errorf("Success = false, want true (%+v)", r)
	}
	if r.StopReason != "end_turn" {
		t.Errorf("StopReason = %q", r.StopReason)
	}
	if r.Text != "Hello world" {
		t.Errorf("Text = %q", r.Text)
	}
}

func TestParseResultError(t *testing.T) {
	stream := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"partial"}}}}
{"jsonrpc":"2.0","id":"req-1","error":{"code":-32000,"message":"boom"}}
`
	r := ParseResult([]byte(stream))
	if r.Success {
		t.Error("Success should be false on error")
	}
	if r.ErrorMessage != "boom" {
		t.Errorf("ErrorMessage = %q", r.ErrorMessage)
	}
	if r.ErrorKind != "" {
		t.Errorf("ErrorKind = %q, want empty", r.ErrorKind)
	}
}

func TestParseResultRateLimitError(t *testing.T) {
	origHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", origHome) }()
	_ = os.Setenv("HOME", "")

	stream := `{"jsonrpc":"2.0","id":2,"error":{"code":-32603,"message":"Internal error: You've hit your limit · resets 9am (UTC)","data":{"errorKind":"rate_limit"}}}` + "\n"
	r := ParseResult([]byte(stream))
	if r.Success {
		t.Error("Success should be false on rate limit error")
	}
	if r.ErrorMessage != "Internal error: You've hit your limit · resets 9am (UTC)" {
		t.Errorf("ErrorMessage = %q", r.ErrorMessage)
	}
	if r.ErrorKind != "rate_limit" {
		t.Errorf("ErrorKind = %q, want %q", r.ErrorKind, "rate_limit")
	}
}

func TestParseResultTruncated(t *testing.T) {
	// Chunks but no terminal result (agent crashed mid-stream).
	stream := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"half"}}}}
{"jsonrpc":"2.0","id":"req-1","resul`
	r := ParseResult([]byte(stream))
	if r.Success {
		t.Error("Success should be false for truncated stream")
	}
	if r.Text != "half" {
		t.Errorf("Text = %q", r.Text)
	}
}

func TestParseResultEmpty(t *testing.T) {
	r := ParseResult(nil)
	if r.Success || r.Text != "" {
		t.Errorf("empty parse = %+v", r)
	}
	if r.Crashed {
		t.Errorf("empty output must not be Crashed (no session to resume)")
	}
}

// TestParseResultCrashedTruncated: a stream with JSON updates but no terminal
// session/prompt result is reported as Crashed=true (signature of a mid-run
// process death — the loop runner will relaunch against the same session).
func TestParseResultCrashedTruncated(t *testing.T) {
	stream := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"working"}}}}
{"jsonrpc":"2.0","id":"req-1","resul`
	r := ParseResult([]byte(stream))
	if !r.Crashed {
		t.Errorf("Crashed = false, want true (%+v)", r)
	}
	if r.Success {
		t.Error("Crashed stream must not be Success")
	}
}

// TestParseResultCrashedAfterSetup: only the init/session-setup results were
// seen, the prompt never produced a terminal result. The stream did produce
// JSON, so the session exists and a restart can resume it — Crashed=true.
func TestParseResultCrashedAfterSetup(t *testing.T) {
	stream := `{"jsonrpc":"2.0","id":0,"result":{"protocolVersion":1}}
{"jsonrpc":"2.0","id":1,"result":{"sessionId":"s1"}}
`
	r := ParseResult([]byte(stream))
	if !r.Crashed {
		t.Errorf("Crashed = false, want true (%+v)", r)
	}
}

// TestParseResultNotCrashedOnSuccess: a clean Success stream must not be
// Crashed.
func TestParseResultNotCrashedOnSuccess(t *testing.T) {
	r := ParseResult([]byte(successStream))
	if r.Crashed {
		t.Errorf("successful run should not be Crashed (%+v)", r)
	}
}

// TestParseResultNotCrashedOnError: an error/* message is a clean failure, not
// a crash — relaunching it would just hit the same error.
func TestParseResultNotCrashedOnError(t *testing.T) {
	stream := `{"jsonrpc":"2.0","id":"req-1","error":{"code":-32000,"message":"boom"}}` + "\n"
	r := ParseResult([]byte(stream))
	if r.Crashed {
		t.Errorf("error stream should not be Crashed (%+v)", r)
	}
}

// TestParseResultInitOnly is the issue #2 reproduction: the stream initializes
// and opens a session (both responses carry a top-level `result`), emits one
// chunk, then stops with no terminal session/prompt result. The init/session
// results must NOT be mistaken for the prompt result.
func TestParseResultInitOnly(t *testing.T) {
	stream := `{"jsonrpc":"2.0","id":0,"result":{"protocolVersion":1}}
{"jsonrpc":"2.0","id":1,"result":{"sessionId":"s1"}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"partial work"}}}}
`
	r := ParseResult([]byte(stream))
	if r.Success {
		t.Errorf("Success should be false when only init/session results were seen (%+v)", r)
	}
	if r.StopReason != "" {
		t.Errorf("StopReason = %q, want empty", r.StopReason)
	}
	if r.Text != "partial work" {
		t.Errorf("Text = %q, want %q", r.Text, "partial work")
	}
}

// TestParseResultRoute verifies that a trailing "<!-- loop-route: TOKEN -->"
// marker is extracted into Result.Route and stripped from Result.Text.
func TestParseResultRoute(t *testing.T) {
	stream := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"All clear.\n\n<!-- loop-route: code-ready -->"}}}}
{"jsonrpc":"2.0","id":"req-1","result":{"stopReason":"end_turn"}}
`
	r := ParseResult([]byte(stream))
	if !r.Success {
		t.Fatalf("Success = false (%+v)", r)
	}
	if r.Route != "code-ready" {
		t.Errorf("Route = %q, want %q", r.Route, "code-ready")
	}
	if r.Text != "All clear." {
		t.Errorf("Text = %q, want %q (marker should be stripped)", r.Text, "All clear.")
	}
}

// TestParseResultNoRoute confirms that without a marker Route is empty and Text
// is untouched.
func TestParseResultNoRoute(t *testing.T) {
	r := ParseResult([]byte(successStream))
	if r.Route != "" {
		t.Errorf("Route = %q, want empty", r.Route)
	}
	if r.Text != "Hello world" {
		t.Errorf("Text = %q", r.Text)
	}
}

// TestParseResultInitThenSuccess is the happy path: init and session/new
// results precede the real session/prompt result. Success is keyed on the
// prompt result's stopReason, not on the earlier setup results.
func TestParseResultInitThenSuccess(t *testing.T) {
	stream := `{"jsonrpc":"2.0","id":0,"result":{"protocolVersion":1}}
{"jsonrpc":"2.0","id":1,"result":{"sessionId":"s1"}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"done"}}}}
{"jsonrpc":"2.0","id":"req-1","result":{"stopReason":"end_turn"}}
`
	r := ParseResult([]byte(stream))
	if !r.Success {
		t.Errorf("Success = false, want true (%+v)", r)
	}
	if r.StopReason != "end_turn" {
		t.Errorf("StopReason = %q, want end_turn", r.StopReason)
	}
	if r.Text != "done" {
		t.Errorf("Text = %q, want %q", r.Text, "done")
	}
}

// TestParseResultFinalMessageOnly is the issue #19 reproduction: the agent
// narrates ("working...") between tool calls, then writes a wrap-up summary
// ("done, opened PR X") after the last tool call. Only the wrap-up belongs in
// the posted comment.
func TestParseResultFinalMessageOnly(t *testing.T) {
	stream := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"working..."}}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"tool_call","toolCallId":"t1","title":"Run checks"}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"tool_call_update","toolCallId":"t1","status":"completed"}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"done, opened PR X"}}}}
{"jsonrpc":"2.0","id":"req-1","result":{"stopReason":"end_turn"}}
`
	r := ParseResult([]byte(stream))
	if !r.Success {
		t.Errorf("Success = false, want true (%+v)", r)
	}
	if r.Text != "done, opened PR X" {
		t.Errorf("Text = %q, want %q", r.Text, "done, opened PR X")
	}
}

// TestParseResultMultipleToolCallRounds verifies that each tool call drops
// the prior narration, so only the chunks after the *last* tool call survive.
func TestParseResultMultipleToolCallRounds(t *testing.T) {
	stream := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Now let me run the checks..."}}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"tool_call","toolCallId":"t1","title":"check"}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Checks pass. "}}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Now let me create a branch..."}}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"tool_call","toolCallId":"t2","title":"git"}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"All "}}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"done."}}}}
{"jsonrpc":"2.0","id":"req-1","result":{"stopReason":"end_turn"}}
`
	r := ParseResult([]byte(stream))
	if !r.Success {
		t.Errorf("Success = false, want true (%+v)", r)
	}
	if r.Text != "All done." {
		t.Errorf("Text = %q, want %q", r.Text, "All done.")
	}
}

// TestParseResultConsecutiveToolCalls covers the edge case where the agent
// fires several tool calls back-to-back without text between them — the
// reset is a no-op when the buffer is already empty.
func TestParseResultConsecutiveToolCalls(t *testing.T) {
	stream := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"first"}}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"tool_call","toolCallId":"t1"}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"tool_call","toolCallId":"t2"}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"tool_call_update","toolCallId":"t2","status":"completed"}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"final"}}}}
{"jsonrpc":"2.0","id":"req-1","result":{"stopReason":"end_turn"}}
`
	r := ParseResult([]byte(stream))
	if r.Text != "final" {
		t.Errorf("Text = %q, want %q", r.Text, "final")
	}
}

// TestParseResultPlanningOnly verifies the no-tool-call path is unchanged:
// a planning run that only writes prose still yields the full concatenation.
func TestParseResultPlanningOnly(t *testing.T) {
	stream := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Plan: "}}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"step 1, "}}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"step 2."}}}}
{"jsonrpc":"2.0","id":"req-1","result":{"stopReason":"end_turn"}}
`
	r := ParseResult([]byte(stream))
	if !r.Success {
		t.Errorf("Success = false, want true (%+v)", r)
	}
	if r.Text != "Plan: step 1, step 2." {
		t.Errorf("Text = %q, want %q", r.Text, "Plan: step 1, step 2.")
	}
}

// TestParseResultAgyTaskUpdateDropped is the issue #576 reproduction: the agy
// wrapper streams subprocess transcripts as plain agent_message_chunk text led
// by "<strong>[Task Update]</strong> ..." instead of ACP tool_call
// notifications. Those chunks must be treated as a tool-call boundary so the
// transcript is dropped and only the agent's final answer survives into
// Result.Text — otherwise the noise ends up in the issue body / comment.
func TestParseResultAgyTaskUpdateDropped(t *testing.T) {
	const taskUpdate = `<strong>[Task Update]</strong> The background task ` + "`abc/task-1`" + ` has finished.\n**Exit Code**: 0\n**Stdout**:\n` + "```\nok  github.com/example/pkg\n```" + `\n**Stderr**:\n` + "```\n```" + `\n`
	stream := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"` + taskUpdate + `"}}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"` + taskUpdate + `"}}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"I have successfully implemented the requested change."}}}}
{"jsonrpc":"2.0","id":"req-1","result":{"stopReason":"end_turn"}}
`
	r := ParseResult([]byte(stream))
	if !r.Success {
		t.Errorf("Success = false, want true (%+v)", r)
	}
	if r.Text != "I have successfully implemented the requested change." {
		t.Errorf("Text = %q, want only the final summary", r.Text)
	}
}

// TestParseResultAgyTaskUpdateOnly covers the worst-case agy stream: every
// chunk is a "[Task Update]" transcript and there is no final summary chunk.
// Result.Text must be empty so the loop never replaces an existing issue body
// (or comment) with stdout/stderr noise — and, per issue #590, a terminal
// result with no message and 0 output tokens is NOT a success: the agent did
// no real work, so the loop must route it through the retry/fail path instead
// of advancing the label.
func TestParseResultAgyTaskUpdateOnly(t *testing.T) {
	stream := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"<strong>[Task Update]</strong> step 1"}}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"[Task Update] step 2 (no <strong>)"}}}}
{"jsonrpc":"2.0","id":"req-1","result":{"stopReason":"end_turn"}}
`
	r := ParseResult([]byte(stream))
	if r.Success {
		t.Errorf("Success = true, want false: an end_turn with no message and 0 output tokens is a hollow run (%+v)", r)
	}
	if r.Text != "" {
		t.Errorf("Text = %q, want empty (all chunks were task-update transcripts)", r.Text)
	}
}

// TestParseResultEmptyEndTurnNotSuccess is the issue #590 reproduction: a
// clean terminal end_turn that carries a usage block of 0/0 and no assistant
// message. The agent produced nothing, so the run must not count as a success
// (which would advance the label and publish an empty managed block).
func TestParseResultEmptyEndTurnNotSuccess(t *testing.T) {
	stream := `{"jsonrpc":"2.0","id":"req-1","result":{"stopReason":"end_turn","usage":{"inputTokens":0,"outputTokens":0}}}` + "\n"
	r := ParseResult([]byte(stream))
	if r.Success {
		t.Errorf("Success = true, want false for an empty 0-token end_turn (%+v)", r)
	}
	if r.StopReason != "end_turn" {
		t.Errorf("StopReason = %q, want end_turn", r.StopReason)
	}
	if r.Crashed {
		t.Errorf("a hollow-but-terminal result is not a crash (it has a stopReason) (%+v)", r)
	}
}

// TestParseResultEndTurnWithTokensButNoText: a genuine run that did its work
// via tool calls and ended on a tool call (no trailing summary text) still
// counts as a success as long as it consumed output tokens — the non-zero
// token count is the evidence the agent actually produced output, so #590's
// guard must not regress this case into a false failure.
func TestParseResultEndTurnWithTokensButNoText(t *testing.T) {
	stream := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"working..."}}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"tool_call","toolCallId":"t1","title":"open PR"}}}
{"jsonrpc":"2.0","id":"req-1","result":{"stopReason":"end_turn","usage":{"inputTokens":1200,"outputTokens":340}}}
`
	r := ParseResult([]byte(stream))
	if !r.Success {
		t.Errorf("Success = false, want true: a tool-call-ending run with output tokens is genuine work (%+v)", r)
	}
	if r.Text != "" {
		t.Errorf("Text = %q, want empty (narration dropped at the tool call)", r.Text)
	}
}

// TestParseResultToolCallBeforeAnyText: a tool call before any agent text
// must not affect the buffer (nothing to reset), and the subsequent chunks
// must be kept as the final message.
func TestParseResultToolCallBeforeAnyText(t *testing.T) {
	stream := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"tool_call","toolCallId":"t1"}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"only message"}}}}
{"jsonrpc":"2.0","id":"req-1","result":{"stopReason":"end_turn"}}
`
	r := ParseResult([]byte(stream))
	if r.Text != "only message" {
		t.Errorf("Text = %q, want %q", r.Text, "only message")
	}
}

func TestParseResultRateLimitErrorWithAccount(t *testing.T) {
	origHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", origHome) }()

	tmp, err := os.MkdirTemp("", "agentloop-test-home")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(tmp) }()

	_ = os.Setenv("HOME", tmp)

	// Write mock .claude.json
	mockConfig := `{"oauthAccount":{"emailAddress":"test-user@googlemail.com"}}`
	if err := os.WriteFile(filepath.Join(tmp, ".claude.json"), []byte(mockConfig), 0o644); err != nil {
		t.Fatal(err)
	}

	stream := `{"jsonrpc":"2.0","id":2,"error":{"code":-32603,"message":"Internal error: You've hit your limit · resets 9am (UTC)","data":{"errorKind":"rate_limit"}}}` + "\n"
	r := ParseResult([]byte(stream))
	if r.Success {
		t.Error("Success should be false on rate limit error")
	}
	wantMsg := "Internal error: You've hit your limit · resets 9am (UTC) (account: test-user@googlemail.com)"
	if r.ErrorMessage != wantMsg {
		t.Errorf("ErrorMessage = %q, want %q", r.ErrorMessage, wantMsg)
	}
}

// TestRateLimitReset covers the message-to-time mapping for Anthropic quota
// errors: it must extract the UTC reset time, honour am/pm and optional
// minutes, roll a past time to "tomorrow", and refuse anything without the
// "(UTC)" marker (Claude's default rendering is local-time, which we cannot
// safely interpret).
func TestRateLimitReset(t *testing.T) {
	noon := time.Date(2026, 6, 7, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name string
		msg  string
		now  time.Time
		want time.Time
		ok   bool
	}{
		{
			name: "9am today (after now)",
			msg:  "Internal error: You've hit your limit · resets 9am (UTC)",
			now:  time.Date(2026, 6, 7, 4, 30, 0, 0, time.UTC),
			want: time.Date(2026, 6, 7, 9, 0, 0, 0, time.UTC),
			ok:   true,
		},
		{
			name: "9am past — rolls to tomorrow",
			msg:  "You've hit your limit · resets 9am (UTC)",
			now:  noon,
			want: time.Date(2026, 6, 8, 9, 0, 0, 0, time.UTC),
			ok:   true,
		},
		{
			name: "10:30pm same day",
			msg:  "resets 10:30pm (UTC)",
			now:  noon,
			want: time.Date(2026, 6, 7, 22, 30, 0, 0, time.UTC),
			ok:   true,
		},
		{
			name: "12am rolls to next midnight",
			msg:  "resets 12am (UTC)",
			now:  noon,
			want: time.Date(2026, 6, 8, 0, 0, 0, 0, time.UTC),
			ok:   true,
		},
		{
			name: "12pm exactly now rolls forward",
			msg:  "resets 12pm (UTC)",
			now:  noon,
			want: time.Date(2026, 6, 8, 12, 0, 0, 0, time.UTC),
			ok:   true,
		},
		{
			name: "case insensitive",
			msg:  "RESETS 3PM (UTC)",
			now:  noon,
			want: time.Date(2026, 6, 7, 15, 0, 0, 0, time.UTC),
			ok:   true,
		},
		{
			// A weekly-limit reset names a full calendar date in an IANA zone
			// that can be days out; schedule the exact instant (issue #1145).
			// 3pm Europe/Berlin on 2026-08-24 is CEST (UTC+2) == 13:00 UTC.
			name: "weekly limit with dated reset in a named zone",
			msg:  "You've hit your weekly limit · resets Aug 24, 3pm (Europe/Berlin)",
			now:  time.Date(2026, 8, 24, 6, 0, 0, 0, time.UTC),
			want: time.Date(2026, 8, 24, 13, 0, 0, 0, time.UTC),
			ok:   true,
		},
		{
			// A dated reset several days out is honoured verbatim, not rolled
			// to "today/tomorrow" like a bare clock time.
			name: "weekly limit dated several days out",
			msg:  "You've hit your weekly limit · resets Aug 27, 9:30am (UTC)",
			now:  time.Date(2026, 8, 24, 6, 0, 0, 0, time.UTC),
			want: time.Date(2026, 8, 27, 9, 30, 0, 0, time.UTC),
			ok:   true,
		},
		{
			// A named date already in the past rolls forward a year, guarding
			// the Dec→Jan boundary (a "Jan 2" reset seen on Dec 31).
			name: "dated reset in the past rolls to next year",
			msg:  "resets Jan 2, 9am (UTC)",
			now:  time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC),
			want: time.Date(2027, 1, 2, 9, 0, 0, 0, time.UTC),
			ok:   true,
		},
		{
			// Full month name is accepted as well as the abbreviation.
			name: "full month name",
			msg:  "resets August 24, 3pm (UTC)",
			now:  time.Date(2026, 8, 24, 6, 0, 0, 0, time.UTC),
			want: time.Date(2026, 8, 24, 15, 0, 0, 0, time.UTC),
			ok:   true,
		},
		{
			// A bare clock time in a named IANA zone (no date) anchors to
			// today in that zone. 9am Europe/Berlin (CEST) == 07:00 UTC.
			name: "bare clock time in a named zone",
			msg:  "resets 9am (Europe/Berlin)",
			now:  time.Date(2026, 8, 24, 4, 0, 0, 0, time.UTC),
			want: time.Date(2026, 8, 24, 7, 0, 0, 0, time.UTC),
			ok:   true,
		},
		{
			// An abbreviation LoadLocation cannot resolve is still rejected:
			// we will not guess at an instant we cannot anchor.
			name: "unresolvable zone abbreviation is rejected",
			msg:  "resets 9am (PST)",
			now:  noon,
			ok:   false,
		},
		{
			name: "missing am/pm is rejected",
			msg:  "resets 9 (UTC)",
			now:  noon,
			ok:   false,
		},
		{
			name: "non-quota error",
			msg:  "boom",
			now:  noon,
			ok:   false,
		},
		{
			// 04:30 PST == 12:30 UTC, so 9am UTC is in the past and rolls
			// to tomorrow — the local-zone input must not change that.
			name: "input from a non-UTC now is normalised to UTC before comparison",
			msg:  "resets 9am (UTC)",
			now:  time.Date(2026, 6, 7, 4, 30, 0, 0, time.FixedZone("PST", -8*3600)),
			want: time.Date(2026, 6, 8, 9, 0, 0, 0, time.UTC),
			ok:   true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := RateLimitReset(tc.msg, tc.now)
			if ok != tc.ok {
				t.Fatalf("ok = %v, want %v (got=%v)", ok, tc.ok, got)
			}
			if !ok {
				return
			}
			if !got.Equal(tc.want) {
				t.Errorf("got %v, want %v", got, tc.want)
			}
			if got.Location() != time.UTC {
				t.Errorf("location = %v, want UTC", got.Location())
			}
		})
	}
}

// TestRateLimitScope pins the weekly-vs-default quota classification the Web UI
// banner heading keys off (issue #1145).
func TestRateLimitScope(t *testing.T) {
	tests := []struct {
		name string
		msg  string
		want string
	}{
		{
			name: "weekly limit",
			msg:  "You've hit your weekly limit · resets Aug 24, 3pm (Europe/Berlin)",
			want: RateLimitScopeWeekly,
		},
		{
			name: "weekly limit case insensitive",
			msg:  "You've hit your WEEKLY LIMIT · resets 3pm (UTC)",
			want: RateLimitScopeWeekly,
		},
		{
			name: "hourly limit is default scope",
			msg:  "You've hit your limit · resets 9am (UTC)",
			want: RateLimitScopeDefault,
		},
		{
			name: "extra-usage limit is default scope",
			msg:  "You're out of extra usage · resets 1pm (UTC)",
			want: RateLimitScopeDefault,
		},
		{
			name: "non-quota message is default scope",
			msg:  "boom",
			want: RateLimitScopeDefault,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := RateLimitScope(tc.msg); got != tc.want {
				t.Errorf("RateLimitScope(%q) = %q, want %q", tc.msg, got, tc.want)
			}
		})
	}
}

func TestParseResultSuccessWithUsage(t *testing.T) {
	stream := `{"jsonrpc":"2.0","id":"req-1","method":"session/prompt","params":{"sessionId":"s1"}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Done"}}}}
{"jsonrpc":"2.0","id":"req-1","result":{"stopReason":"end_turn","usage":{"inputTokens":1234,"outputTokens":567}}}
`
	r := ParseResult([]byte(stream))
	if !r.Success {
		t.Errorf("Success = false, want true (%+v)", r)
	}
	if r.InputTokens != 1234 {
		t.Errorf("InputTokens = %d, want 1234", r.InputTokens)
	}
	if r.OutputTokens != 567 {
		t.Errorf("OutputTokens = %d, want 567", r.OutputTokens)
	}
}

// TestParseResultAcpx012Usage covers the acpx 0.12 shape: the terminal
// result carries the full cache-read / cache-write / total breakdown, and
// interleaved usage_update ticks carry the live context-window position
// plus an occasional {cost:{amount,currency:USD}} object. Every new field
// on Result must survive from a real-world stream shape (issue #809).
func TestParseResultAcpx012Usage(t *testing.T) {
	stream := `{"jsonrpc":"2.0","id":"req-1","method":"session/prompt","params":{"sessionId":"s1"}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"usage_update","used":10000,"size":1000000}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Done"}}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"usage_update","used":28162,"size":1000000,"cost":{"amount":0.144988,"currency":"USD"}}}}
{"jsonrpc":"2.0","id":"req-1","result":{"stopReason":"end_turn","usage":{"inputTokens":8,"outputTokens":1638,"cachedReadTokens":66925,"cachedWriteTokens":11086,"totalTokens":79657}}}
`
	r := ParseResult([]byte(stream))
	if !r.Success {
		t.Fatalf("Success = false, want true (%+v)", r)
	}
	if r.InputTokens != 8 || r.OutputTokens != 1638 {
		t.Errorf("in/out = %d/%d, want 8/1638", r.InputTokens, r.OutputTokens)
	}
	if r.CachedReadTokens != 66925 {
		t.Errorf("CachedReadTokens = %d, want 66925", r.CachedReadTokens)
	}
	if r.CachedWriteTokens != 11086 {
		t.Errorf("CachedWriteTokens = %d, want 11086", r.CachedWriteTokens)
	}
	if r.TotalTokens != 79657 {
		t.Errorf("TotalTokens = %d, want 79657", r.TotalTokens)
	}
	if r.ContextUsed != 28162 || r.ContextSize != 1000000 {
		t.Errorf("context = %d/%d, want 28162/1000000", r.ContextUsed, r.ContextSize)
	}
	if r.CostUSD < 0.14498 || r.CostUSD > 0.14499 {
		t.Errorf("CostUSD = %v, want ~0.144988", r.CostUSD)
	}
}

// TestParseResultUsageUpdateOnly: a stream that reports the breakdown only
// via a usage_update _meta.usage envelope and never emits a terminal result.
// The tokens must still be captured, so loop.go's hollow-run heuristic (which
// looks at InputTokens+OutputTokens on a Crashed result) no longer treats
// this as a hollow run.
func TestParseResultUsageUpdateOnly(t *testing.T) {
	stream := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"working"}}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"usage_update","used":50000,"size":200000,"_meta":{"usage":{"inputTokens":42,"outputTokens":17,"cachedReadTokens":10000,"cachedWriteTokens":500,"totalTokens":10559}}}}}
`
	r := ParseResult([]byte(stream))
	if r.Success {
		t.Error("Success must be false when no terminal result was seen")
	}
	if !r.Crashed {
		t.Error("Crashed must be true when the stream carried updates but no terminal result")
	}
	if r.InputTokens != 42 || r.OutputTokens != 17 {
		t.Errorf("in/out = %d/%d, want 42/17", r.InputTokens, r.OutputTokens)
	}
	if r.CachedReadTokens != 10000 || r.CachedWriteTokens != 500 || r.TotalTokens != 10559 {
		t.Errorf("breakdown = %d/%d/%d, want 10000/500/10559",
			r.CachedReadTokens, r.CachedWriteTokens, r.TotalTokens)
	}
	if r.ContextUsed != 50000 || r.ContextSize != 200000 {
		t.Errorf("context = %d/%d, want 50000/200000", r.ContextUsed, r.ContextSize)
	}
}

// TestParseResultUsageUpdateSnakeCaseAliases confirms the snake_case aliases
// acpx's runtime.js normalises are decoded — a future adapter may emit them
// instead of the camelCase ones (issue #809).
func TestParseResultUsageUpdateSnakeCaseAliases(t *testing.T) {
	stream := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"usage_update","_meta":{"usage":{"input_tokens":11,"output_tokens":22,"cache_read_input_tokens":33,"cache_creation_input_tokens":44,"total_tokens":110}}}}}
`
	r := ParseResult([]byte(stream))
	if r.InputTokens != 11 || r.OutputTokens != 22 {
		t.Errorf("in/out = %d/%d, want 11/22", r.InputTokens, r.OutputTokens)
	}
	if r.CachedReadTokens != 33 || r.CachedWriteTokens != 44 || r.TotalTokens != 110 {
		t.Errorf("breakdown = %d/%d/%d, want 33/44/110",
			r.CachedReadTokens, r.CachedWriteTokens, r.TotalTokens)
	}
}

// TestParseResultTerminalWinsOverUsageUpdate pins the tie-break rule: a
// running usage_update reports a partial breakdown, then the terminal
// prompt result carries the authoritative one. Result must reflect the
// terminal values — including a zero for a field the running tick had
// populated, so that a hollow terminal (issue #590) never inherits stale
// non-zero counts.
func TestParseResultTerminalWinsOverUsageUpdate(t *testing.T) {
	stream := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"usage_update","used":9,"size":200000,"_meta":{"usage":{"inputTokens":9999,"outputTokens":8888,"cachedReadTokens":7777,"cachedWriteTokens":6666,"totalTokens":33330}}}}}
{"jsonrpc":"2.0","id":"req-1","result":{"stopReason":"end_turn","usage":{"inputTokens":10,"outputTokens":20,"cachedReadTokens":30,"cachedWriteTokens":40,"totalTokens":100}}}
`
	r := ParseResult([]byte(stream))
	if r.InputTokens != 10 || r.OutputTokens != 20 {
		t.Errorf("in/out = %d/%d, want 10/20", r.InputTokens, r.OutputTokens)
	}
	if r.CachedReadTokens != 30 || r.CachedWriteTokens != 40 || r.TotalTokens != 100 {
		t.Errorf("terminal must overwrite usage_update: got %d/%d/%d, want 30/40/100",
			r.CachedReadTokens, r.CachedWriteTokens, r.TotalTokens)
	}
	// Context position stays from the last usage_update — the terminal
	// prompt result never carries used/size.
	if r.ContextUsed != 9 || r.ContextSize != 200000 {
		t.Errorf("context = %d/%d, want 9/200000", r.ContextUsed, r.ContextSize)
	}
}

// TestParseResultNonUSDCostDropped verifies that a hypothetical non-USD cost
// object is discarded rather than silently converted — a future currency
// would need explicit handling before we started attributing spend.
func TestParseResultNonUSDCostDropped(t *testing.T) {
	stream := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"usage_update","used":1,"size":2,"cost":{"amount":1.23,"currency":"EUR"}}}}
{"jsonrpc":"2.0","id":"req-1","result":{"stopReason":"end_turn","usage":{"inputTokens":1,"outputTokens":1}}}
`
	r := ParseResult([]byte(stream))
	if r.CostUSD != 0 {
		t.Errorf("CostUSD = %v, want 0 for non-USD currency", r.CostUSD)
	}
}

// TestParseResultLegacy010ShapeStillParses confirms the acpx 0.10-shaped
// stream (no usage_update, only inputTokens/outputTokens in the terminal
// usage) still lands on the same InputTokens/OutputTokens and leaves every
// new field at its zero value. This is the regression guard the issue #809
// acceptance criteria calls out explicitly.
func TestParseResultLegacy010ShapeStillParses(t *testing.T) {
	r := ParseResult([]byte(successStream))
	if !r.Success {
		t.Fatalf("Success = false (%+v)", r)
	}
	if r.CachedReadTokens != 0 || r.CachedWriteTokens != 0 || r.TotalTokens != 0 {
		t.Errorf("breakdown fields must be zero on 0.10 stream, got %d/%d/%d",
			r.CachedReadTokens, r.CachedWriteTokens, r.TotalTokens)
	}
	if r.CostUSD != 0 {
		t.Errorf("CostUSD = %v, want 0 on a 0.10 stream", r.CostUSD)
	}
	// The successStream fixture *does* carry a usage_update tick with
	// used/size, which acpx 0.10 already emitted — so ContextUsed/Size are
	// populated here even though we call the fixture "0.10-shaped". That is
	// intentional and matches acpx's own runtime: the context position was
	// always live; only the token breakdown is new in 0.12.
	if r.ContextUsed == 0 || r.ContextSize == 0 {
		t.Errorf("context position from usage_update must survive, got %d/%d",
			r.ContextUsed, r.ContextSize)
	}
}

func TestTransientError(t *testing.T) {
	transient := []string{
		"Internal error: API Error: Stream idle timeout - partial response received",
		"Overloaded",
		"connection reset by peer",
		"i/o timeout",
		"upstream request timeout",
		"503 Service Unavailable",
		"502 Bad Gateway",
		"Error 529: overloaded_error",
		"context deadline exceeded",
		"unexpected EOF",
	}
	for _, msg := range transient {
		if !TransientError(msg) {
			t.Errorf("TransientError(%q) = false, want true", msg)
		}
	}

	genuine := []string{
		"",
		"boom",
		"tool execution failed: file not found",
		"the model refused to answer",
		"invalid request: missing field",
	}
	for _, msg := range genuine {
		if TransientError(msg) {
			t.Errorf("TransientError(%q) = true, want false", msg)
		}
	}
}

// TestTransientErrorQueueOwnerStartFailure pins the retry classification of
// acpx's "Session queue owner failed to start" wrapper. The deterministic
// permission failure that produced this message across the 2026-07-12/13
// outage (root-owned $HOME/.acpx/queues emptyDir → uid-1000 chmod EPERM →
// queue-owner dies silently) is now fixed at the mount (#814) and caught
// before acpx runs by the worker preflight (#816). What remains — a
// hypothesised startup race we have never observed — is retried against the
// same session; see transientErrorRE for the full rationale. It must never be
// classified as an auth failure (which parked the whole fleet on a healthy
// credential) or a genuine failure (which would escalate on a race).
func TestTransientErrorQueueOwnerStartFailure(t *testing.T) {
	msg := "Session queue owner failed to start for session b3b30f91-7cb3-4133-be3e-c2e4269addcd"
	if !TransientError(msg) {
		t.Errorf("TransientError(%q) = false, want true", msg)
	}
	if AuthError(msg) {
		t.Errorf("AuthError(%q) = true, want false — a queue-owner startup failure is not an auth failure", msg)
	}
}

// TestAuthError covers the AuthError classifier (issue #733). Any of the
// Claude re-auth signatures must trigger the fleet-wide park path in
// finishOne, and no genuine agent failure or transient error may be
// misclassified as an auth hold (that would silently pause the loop on
// every run instead of escalating).
func TestAuthError(t *testing.T) {
	authFailures := []string{
		"Failed to authenticate. API Error: 401 Invalid authentication credentials",
		"Internal error: Failed to authenticate. API Error: 401",
		"401 Invalid authentication credentials",
		"invalid api key",
		"invalid oauth token",
		"invalid authentication credentials",
		"authentication_failed",
		// Issue #1435: Claude Code reports an unrenewable fleet credential with
		// several different wordings. Only "failed to authenticate" matched, so
		// the others took the generic failure path — posting their misleading
		// "usually transient; retry ... close other Claude Code processes" text
		// to the issue and burning the infra retry budget on runs that could
		// never succeed, instead of arming the auth hold and asking the
		// operator to reconnect.
		"Internal error: Failed to refresh OAuth token: another Claude Code process is " +
			"refreshing it or exited mid-refresh. This is usually transient; retry in a minute, " +
			"and if it persists close other Claude Code processes or sign in again",
		"Failed to refresh OAuth token",
		"Internal error: Failed to authenticate: OAuth session expired and could not be refreshed",
		"OAuth session expired",
	}
	for _, msg := range authFailures {
		if !AuthError(msg) {
			t.Errorf("AuthError(%q) = false, want true", msg)
		}
	}
	nonAuth := []string{
		"",
		"boom",
		"Internal error: You've hit your limit · resets 9am (UTC)",
		"tool execution failed: file not found",
		"the model refused to answer",
		"invalid request: missing field",
		"503 Service Unavailable",
		// Issue #801. acpx prints a session banner before every prompt whose
		// trailing field is its SessionConnectionStatus — only ever
		// "connected" or "needs reconnect". "needs reconnect" means no queue
		// owner is running for this session yet, which is true on 100% of our
		// runs (one fresh worker Pod per issue) including the ones that
		// succeed. Treating it as an auth error parked every loop fleet-wide
		// on a healthy token. It must never match again.
		"agent needs reconnect",
		"needs reconnect",
		"[acpx] session agentloop-agentloop-issue-799 (b3b30f91) · /data/issues/799 · agent needs reconnect",
		// The generic startup wrapper that accompanied it is not auth either;
		// it is transient (see TestTransientErrorQueueOwnerStartFailure).
		"Session queue owner failed to start for session b3b30f91",
		// Neighbouring wording that must NOT arm a fleet-wide hold: refreshing
		// a *file* or a UI view has nothing to do with the OAuth credential.
		"failed to refresh the run list",
		"could not refresh cache",
	}
	for _, msg := range nonAuth {
		if AuthError(msg) {
			t.Errorf("AuthError(%q) = true, want false", msg)
		}
	}
}

// TestAuthErrorLine covers the multi-line variant used to scan an agent stderr
// tail: it must return the single line carrying a genuine re-auth signature, so
// the park comment quotes that line rather than the whole blob, and "" when no
// line matches.
//
// The scan still earns its keep — an agent that dies before writing output.json
// can leave a real 401 on stderr and nowhere else — but it must ignore acpx's
// session banner, which is on every stderr tail we ever collect (issue #801).
func TestAuthErrorLine(t *testing.T) {
	tail := "[acpx] starting session\n" +
		"[acpx] session agentloop-agentloop-issue-787 (b3b30f91) · /data/issues/787 · agent needs reconnect\n" +
		"Failed to authenticate. API Error: 401 Invalid authentication credentials\n"
	got := AuthErrorLine(tail)
	if !strings.Contains(got, "Failed to authenticate") {
		t.Errorf("AuthErrorLine returned %q, want the line carrying the genuine 401", got)
	}
	if strings.Contains(got, "needs reconnect") {
		t.Errorf("AuthErrorLine must not treat the acpx session banner as auth, got %q", got)
	}
	if strings.Contains(got, "starting session") {
		t.Errorf("AuthErrorLine must return only the matching line, got %q", got)
	}
	// A stderr tail carrying nothing but the banner (the shape of every
	// startup failure we saw in production) must yield no auth signature at
	// all — this is the regression that parked the fleet.
	bannerOnly := "[acpx] starting session\n" +
		"[acpx] session agentloop-agentloop-issue-799 (b3b30f91) · /data/issues/799 · agent needs reconnect\n"
	if l := AuthErrorLine(bannerOnly); l != "" {
		t.Errorf("AuthErrorLine on a banner-only tail = %q, want \"\" (issue #801)", l)
	}
	if l := AuthErrorLine("[acpx] starting session\n[acpx] tool failed: file not found\n"); l != "" {
		t.Errorf("AuthErrorLine on a non-auth tail = %q, want \"\"", l)
	}
	if l := AuthErrorLine(""); l != "" {
		t.Errorf("AuthErrorLine(\"\") = %q, want \"\"", l)
	}
}

// TestIsAuthError covers the Result-level auth classifier: the errorKind
// signal ("authentication_failed") wins on newer acpx builds; older builds
// only populate the message text so text-only detection must still fire.
func TestIsAuthError(t *testing.T) {
	if !IsAuthError(Result{ErrorKind: "authentication_failed"}) {
		t.Error("IsAuthError should trigger on ErrorKind alone")
	}
	if !IsAuthError(Result{ErrorMessage: "Failed to authenticate. API Error: 401"}) {
		t.Error("IsAuthError should trigger on message-only auth failures (older acpx)")
	}
	if IsAuthError(Result{ErrorMessage: "boom"}) {
		t.Error("IsAuthError must not fire on unrelated failures")
	}
	if IsAuthError(Result{}) {
		t.Error("IsAuthError must not fire on an empty result")
	}
}

// TestParseResultModelFromSessionNew is issue #975: the effective model is
// read from the ACP session/new response's model-state (models.currentModelId).
// The response lands at the very start of the stream, so the model is captured
// even when the run is later killed mid-turn.
func TestParseResultModelFromSessionNew(t *testing.T) {
	stream := `{"jsonrpc":"2.0","id":0,"result":{"protocolVersion":1}}
{"jsonrpc":"2.0","id":1,"result":{"sessionId":"s1","models":{"currentModelId":"claude-opus-4-8","availableModels":[{"modelId":"claude-opus-4-8"},{"modelId":"claude-sonnet-4-5"}]}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"done"}}}}
{"jsonrpc":"2.0","id":"req-1","result":{"stopReason":"end_turn"}}
`
	r := ParseResult([]byte(stream))
	if r.Model != "claude-opus-4-8" {
		t.Errorf("Model = %q, want claude-opus-4-8", r.Model)
	}
}

// TestParseResultModelCapturedBeforeCrash mirrors the issue's killed-at-timeout
// case: the model-state arrives, the run streams a usage_update, then the
// process dies with no terminal result. The model must still be recorded.
func TestParseResultModelCapturedBeforeCrash(t *testing.T) {
	stream := `{"jsonrpc":"2.0","id":1,"result":{"sessionId":"s1","models":{"currentModelId":"claude-sonnet-4-5"}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"usage_update","used":169808,"size":200000}}}
`
	r := ParseResult([]byte(stream))
	if r.Model != "claude-sonnet-4-5" {
		t.Errorf("Model = %q, want claude-sonnet-4-5", r.Model)
	}
	if r.Crashed != true {
		t.Errorf("Crashed = %v, want true (no terminal result)", r.Crashed)
	}
	if r.ContextSize != 200000 {
		t.Errorf("ContextSize = %d, want 200000", r.ContextSize)
	}
}

// TestParseResultModelFromMeta covers an adapter that reports the model in a
// `_meta.claudeCode` hint on the terminal result instead of the SessionModelState.
func TestParseResultModelFromMeta(t *testing.T) {
	stream := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"hi"}}}}
{"jsonrpc":"2.0","id":"req-1","result":{"stopReason":"end_turn","_meta":{"claudeCode":{"model":"claude-haiku-4-5"}}}}
`
	r := ParseResult([]byte(stream))
	if r.Model != "claude-haiku-4-5" {
		t.Errorf("Model = %q, want claude-haiku-4-5", r.Model)
	}
}

// TestParseResultNoModel asserts a stream that carries no model id leaves Model
// empty — recording nothing is preferred over recording a wrong value (#975).
func TestParseResultNoModel(t *testing.T) {
	r := ParseResult([]byte(successStream))
	if r.Model != "" {
		t.Errorf("Model = %q, want empty (no model id in stream)", r.Model)
	}
}

// TestWindDownTimeoutRecord proves a worker that appends the synthetic wind-down
// record to a partial stream yields a non-success terminus classified as a
// timeout (not a crash), which the leader routes to the timeout-resume budget
// (issue #1200).
func TestWindDownTimeoutRecord(t *testing.T) {
	var buf strings.Builder
	// A partial run: the agent did work but never reached a terminal result.
	buf.WriteString(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"halfway"}}}}` + "\n")
	if err := writeTimeoutTerminalRecord(&buf); err != nil {
		t.Fatalf("writeTimeoutTerminalRecord: %v", err)
	}

	r := ParseResult([]byte(buf.String()))
	if r.Success {
		t.Error("Success should be false after a wind-down")
	}
	if r.ErrorKind != TimeoutErrorKind {
		t.Errorf("ErrorKind = %q, want %q", r.ErrorKind, TimeoutErrorKind)
	}
	if r.Crashed {
		t.Error("Crashed should be false: a wind-down is a clean timeout terminus, not a truncated stream")
	}
	if r.ErrorMessage == "" {
		t.Error("ErrorMessage should carry the wind-down explanation")
	}
}

func TestInsufficientCredits(t *testing.T) {
	cases := []struct {
		name    string
		stream  string
		want    bool
		wantErr string
	}{
		{
			name: "OpenRouter 402 json error",
			stream: `{"jsonrpc":"2.0","id":"req-1","error":{"code":-32603,"message":"API Error: 402 Payment Required: User has insufficient credits to complete this generation"}}
`,
			want:    true,
			wantErr: "insufficient_credits",
		},
		{
			name: "OpenRouter insufficient credits phrasing",
			stream: `{"jsonrpc":"2.0","id":"req-1","error":{"code":-32603,"message":"insufficient credits"}}
`,
			want:    true,
			wantErr: "insufficient_credits",
		},
		{
			name: "OpenRouter errorKind already set",
			stream: `{"jsonrpc":"2.0","id":"req-1","error":{"code":-32603,"message":"something else","data":{"errorKind":"insufficient_credits"}}}
`,
			want:    true,
			wantErr: "insufficient_credits",
		},
		{
			name: "standard success",
			stream: `{"jsonrpc":"2.0","id":"req-1","result":{"stopReason":"end_turn","usage":{"inputTokens":1,"outputTokens":1}}}
`,
			want: false,
		},
		{
			name: "rate limit error is not insufficient credits",
			stream: `{"jsonrpc":"2.0","id":"req-1","error":{"code":-32603,"message":"rate limit exceeded","data":{"errorKind":"rate_limit"}}}
`,
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := ParseResult([]byte(tc.stream))
			if got := IsInsufficientCredits(res); got != tc.want {
				t.Errorf("IsInsufficientCredits = %v, want %v", got, tc.want)
			}
			if tc.wantErr != "" && res.ErrorKind != tc.wantErr {
				t.Errorf("ErrorKind = %q, want %q", res.ErrorKind, tc.wantErr)
			}
		})
	}
}

// TestParseResultGeminiQuotaUsage is the issue #1384 regression: gemini
// (`gemini --acp`) reports usage under result._meta.quota (not result.usage)
// and its session/new model-state is the generic "auto". Before the fix this
// recorded 0 tokens and model "auto", disabling the per-issue cost cap. The
// stream below is the real shape from check-conditions#54 (issue #1384) plus a
// session/new "auto" model-state, so this asserts tokens AND that the concrete
// model overrides "auto".
func TestParseResultGeminiQuotaUsage(t *testing.T) {
	stream := `{"jsonrpc":"2.0","id":1,"result":{"sessionId":"s1","models":{"currentModelId":"auto"}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"done"}}}}
{"jsonrpc":"2.0","id":4,"result":{"stopReason":"end_turn","_meta":{"quota":{"token_count":{"input_tokens":156669,"output_tokens":740},"model_usage":[{"model":"gemini-3.1-pro-preview-customtools","token_count":{"input_tokens":156669,"output_tokens":740}}]}}}}
`
	r := ParseResult([]byte(stream))
	if !r.Success {
		t.Fatalf("Success = false, want true: %+v", r)
	}
	if r.InputTokens != 156669 {
		t.Errorf("InputTokens = %d, want 156669 (read from _meta.quota.token_count)", r.InputTokens)
	}
	if r.OutputTokens != 740 {
		t.Errorf("OutputTokens = %d, want 740 (read from _meta.quota.token_count)", r.OutputTokens)
	}
	if r.Model != "gemini-3.1-pro-preview-customtools" {
		t.Errorf("Model = %q, want gemini-3.1-pro-preview-customtools (the resolved model must override the \"auto\" session model-state)", r.Model)
	}
	// The cost cap must now price the run instead of seeing $0.
	if got := EstimateCostUSD(r); got <= 0 {
		t.Errorf("EstimateCostUSD = %v, want > 0 so the cap can trigger", got)
	}
}

// TestParseResultGeminiQuotaSumsModelUsage: when the top-level token_count is
// absent, the per-model model_usage[] counts are summed so a multi-model run
// still prices correctly.
func TestParseResultGeminiQuotaSumsModelUsage(t *testing.T) {
	stream := `{"jsonrpc":"2.0","id":4,"result":{"stopReason":"end_turn","_meta":{"quota":{"model_usage":[{"model":"gemini-3.5-flash","token_count":{"input_tokens":100,"output_tokens":10}},{"model":"gemini-3.1-pro-preview","token_count":{"input_tokens":200,"output_tokens":20}}]}}}}
`
	r := ParseResult([]byte(stream))
	if r.InputTokens != 300 || r.OutputTokens != 30 {
		t.Errorf("tokens = (%d,%d), want (300,30) summed across model_usage[]", r.InputTokens, r.OutputTokens)
	}
	if r.Model != "gemini-3.5-flash" {
		t.Errorf("Model = %q, want gemini-3.5-flash (first model_usage entry)", r.Model)
	}
}

// TestParseResultClaudeUsageUnaffectedByQuotaField: a Claude terminal result
// (result.usage present, no _meta.quota) must keep parsing exactly as before —
// the gemini branch must not regress the Claude path.
func TestParseResultClaudeUsageUnaffectedByQuotaField(t *testing.T) {
	stream := `{"jsonrpc":"2.0","id":1,"result":{"sessionId":"s1","models":{"currentModelId":"claude-opus-4-8"}}}
{"jsonrpc":"2.0","id":"req-1","result":{"stopReason":"end_turn","usage":{"inputTokens":1200,"outputTokens":340}}}
`
	r := ParseResult([]byte(stream))
	if r.InputTokens != 1200 || r.OutputTokens != 340 {
		t.Errorf("tokens = (%d,%d), want (1200,340)", r.InputTokens, r.OutputTokens)
	}
	if r.Model != "claude-opus-4-8" {
		t.Errorf("Model = %q, want claude-opus-4-8", r.Model)
	}
}

// TestParseResultGeminiQuotaPerFieldFallback: a top-level token_count that
// carries only one field must fall back to the model_usage[] sum for the
// missing field (not suppress it), so a zero field can't silently disable the
// cap for the other.
func TestParseResultGeminiQuotaPerFieldFallback(t *testing.T) {
	stream := `{"jsonrpc":"2.0","id":4,"result":{"stopReason":"end_turn","_meta":{"quota":{"token_count":{"output_tokens":50},"model_usage":[{"model":"gemini-3.5-flash","token_count":{"input_tokens":400,"output_tokens":50}}]}}}}
`
	r := ParseResult([]byte(stream))
	if r.InputTokens != 400 {
		t.Errorf("InputTokens = %d, want 400 (per-field fallback to model_usage sum)", r.InputTokens)
	}
	if r.OutputTokens != 50 {
		t.Errorf("OutputTokens = %d, want 50 (authoritative top-level field kept)", r.OutputTokens)
	}
}

// TestParseResultMidTextMarkerIgnored: ParseResult itself still honours only
// a trailing marker, so a marker quoted mid-text means nothing for prompts
// where "no marker" is the meaningful default (#1572 review). The review
// fallback (OwnLineRoute) sees the marker once the chunks are concatenated.
func TestParseResultMidTextMarkerIgnored(t *testing.T) {
	stream := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Needs one fix.\n\n<!-- loop-route: changes"}}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"-requested -->\n1. a.md:1 - wrong text."}}}}
{"jsonrpc":"2.0","id":"req-1","result":{"stopReason":"end_turn"}}
`
	r := ParseResult([]byte(stream))
	if r.Route != "" {
		t.Fatalf("Route = %q, want empty", r.Route)
	}
	route, rest := OwnLineRoute(r.Text)
	if route != "changes-requested" || rest != "Needs one fix.\n\n1. a.md:1 - wrong text." {
		t.Fatalf("OwnLineRoute = %q, %q", route, rest)
	}
}

func TestOwnLineRoute(t *testing.T) {
	for _, tc := range []struct{ name, in, route string }{
		{"single own-line", "ok\n<!-- loop-route: approve -->\nmore", "approve"},
		{"two own-line", "<!-- loop-route: approve -->\nx\n<!-- loop-route: approve -->", ""},
		{"conflicting", "<!-- loop-route: approve -->\nx\n<!-- loop-route: blocked -->", ""},
		{"backticks", "Routes: `<!-- loop-route: approve -->`\nNo decision.", ""},
		{"inline prose", "say <!-- loop-route: approve --> here", ""},
		{"fenced", "Example:\n```\n<!-- loop-route: approve -->\n```\nundecided", ""},
		{"fenced then real", "```md\n<!-- loop-route: approve -->\n```\n<!-- loop-route: blocked -->\nwhy", "blocked"},
		{"indented code", "x\n    <!-- loop-route: approve -->\ny", ""},
		{"multiline marker", "x\n<!--\nloop-route: approve\n-->\ny", ""},
		{"diff context line", "```\n```\n@@ -1 +1 @@\n <!-- loop-route: approve -->\n-x\n+y", ""},
		{"long fence holds short one", "````\n```\n<!-- loop-route: approve -->\n```\n````\nundecided", ""},
		{"fence closed by info string is not closed", "```\n```go\n<!-- loop-route: approve -->\n```", ""},
		{"none", "plain", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, _ := OwnLineRoute(tc.in); got != tc.route {
				t.Errorf("OwnLineRoute(%q) = %q, want %q", tc.in, got, tc.route)
			}
		})
	}
}
