package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestParseTranscriptHappyPath covers the typical session: agent thought,
// tool call (pending) + update (rawInput, completed status, output), agent
// message and the terminal result with usage. The tool_call / tool_call_update
// pair must collapse into a single Entry.
func TestParseTranscriptHappyPath(t *testing.T) {
	stream := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"thinking..."}}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"_meta":{"claudeCode":{"toolName":"Bash"}},"toolCallId":"t1","sessionUpdate":"tool_call","rawInput":{},"status":"pending","title":"Terminal","kind":"execute","content":[]}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"_meta":{"claudeCode":{"toolName":"Bash"}},"toolCallId":"t1","sessionUpdate":"tool_call_update","rawInput":{"command":"ls"},"title":"ls"}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"_meta":{"claudeCode":{"toolName":"Bash"}},"toolCallId":"t1","sessionUpdate":"tool_call_update","status":"completed","content":[{"type":"content","content":{"type":"text","text":"a\nb\nc"}}]}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Done."}}}}
{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn","usage":{"inputTokens":42,"outputTokens":17}}}
`
	got := ParseTranscript([]byte(stream))
	if !got.Success {
		t.Fatalf("Success=false, want true (%+v)", got)
	}
	if got.StopReason != "end_turn" {
		t.Errorf("StopReason=%q", got.StopReason)
	}
	if got.InputTokens != 42 || got.OutputTokens != 17 {
		t.Errorf("tokens = in=%d out=%d, want 42/17", got.InputTokens, got.OutputTokens)
	}

	// Expected sequence: thought, single tool call, final message, result.
	wantKinds := []string{
		EntryAgentThought, EntryToolCall, EntryAgentMessage, EntryResult,
	}
	if len(got.Entries) != len(wantKinds) {
		t.Fatalf("got %d entries, want %d: %+v", len(got.Entries), len(wantKinds), got.Entries)
	}
	for i, k := range wantKinds {
		if got.Entries[i].Kind != k {
			t.Errorf("entry %d kind = %q, want %q", i, got.Entries[i].Kind, k)
		}
	}
	tool := got.Entries[1]
	if tool.Tool != "Bash" {
		t.Errorf("tool name = %q, want Bash", tool.Tool)
	}
	if tool.Title != "ls" {
		t.Errorf("merged title = %q, want %q", tool.Title, "ls")
	}
	if tool.Status != "completed" {
		t.Errorf("merged status = %q, want completed", tool.Status)
	}
	if !strings.Contains(tool.Input, `"command": "ls"`) {
		t.Errorf("input not merged: %q", tool.Input)
	}
	if tool.Output != "a\nb\nc" {
		t.Errorf("output = %q, want a\\nb\\nc", tool.Output)
	}
	if got.Entries[2].Text != "Done." {
		t.Errorf("final message = %q", got.Entries[2].Text)
	}
}

// TestParseTranscriptError records a JSON-RPC error as an Entry and clears
// Success.
func TestParseTranscriptError(t *testing.T) {
	stream := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"trying"}}}}
{"jsonrpc":"2.0","id":2,"error":{"code":-32603,"message":"boom","data":{"errorKind":"rate_limit"}}}
`
	got := ParseTranscript([]byte(stream))
	if got.Success {
		t.Error("Success must be false on error")
	}
	if got.ErrorMessage != "boom" {
		t.Errorf("ErrorMessage = %q", got.ErrorMessage)
	}
	if got.ErrorKind != "rate_limit" {
		t.Errorf("ErrorKind = %q", got.ErrorKind)
	}
	lastKind := got.Entries[len(got.Entries)-1].Kind
	if lastKind != EntryError {
		t.Errorf("last entry kind = %q, want %q", lastKind, EntryError)
	}
}

// TestParseTranscriptMessageChunksConcatenate ensures consecutive
// agent_message_chunks fold into one entry (long final messages are one
// readable block, not 50 single-line rows).
func TestParseTranscriptMessageChunksConcatenate(t *testing.T) {
	stream := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Hello "}}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"world"}}}}
{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn"}}
`
	got := ParseTranscript([]byte(stream))
	if len(got.Entries) != 2 {
		t.Fatalf("got %d entries, want 2 (message + result): %+v", len(got.Entries), got.Entries)
	}
	if got.Entries[0].Text != "Hello world" {
		t.Errorf("concatenated text = %q", got.Entries[0].Text)
	}
}

// TestParseTranscriptIgnoresUnknownUpdates: unknown sessionUpdate values
// (usage_update, available_commands_update) must not crash the parser or
// produce stray entries.
func TestParseTranscriptIgnoresUnknownUpdates(t *testing.T) {
	stream := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"available_commands_update","availableCommands":[{"name":"x"}]}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"usage_update","used":24778,"size":200000}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"something_new","foo":"bar"}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"only thing kept"}}}}
{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn"}}
`
	got := ParseTranscript([]byte(stream))
	if len(got.Entries) != 2 {
		t.Fatalf("got %d entries, want 2: %+v", len(got.Entries), got.Entries)
	}
	if got.Entries[0].Text != "only thing kept" {
		t.Errorf("entry = %q", got.Entries[0].Text)
	}
}

// TestParseTranscriptAcpx012Usage covers the acpx 0.12 shape: the terminal
// result carries the full cache-read / cache-write / total breakdown, and
// interleaved usage_update ticks carry the live context-window position
// plus a USD cost on the last tick (issue #809). ParseTranscript must
// expose every field alongside ParseResult so the run detail page can
// render them without a second decode.
func TestParseTranscriptAcpx012Usage(t *testing.T) {
	stream := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"usage_update","used":100,"size":1000000}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Done"}}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"usage_update","used":28162,"size":1000000,"cost":{"amount":0.144988,"currency":"USD"}}}}
{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn","usage":{"inputTokens":8,"outputTokens":1638,"cachedReadTokens":66925,"cachedWriteTokens":11086,"totalTokens":79657}}}
`
	got := ParseTranscript([]byte(stream))
	if got.CachedReadTokens != 66925 || got.CachedWriteTokens != 11086 || got.TotalTokens != 79657 {
		t.Errorf("breakdown = %d/%d/%d, want 66925/11086/79657",
			got.CachedReadTokens, got.CachedWriteTokens, got.TotalTokens)
	}
	if got.ContextUsed != 28162 || got.ContextSize != 1000000 {
		t.Errorf("context = %d/%d, want 28162/1000000", got.ContextUsed, got.ContextSize)
	}
	if got.CostUSD < 0.14498 || got.CostUSD > 0.14499 {
		t.Errorf("CostUSD = %v, want ~0.144988", got.CostUSD)
	}
}

// TestParseTranscriptGarbledLineSkipped: a non-JSON line in the middle of the
// stream is skipped, not fatal — matches ParseResult's behaviour.
func TestParseTranscriptGarbledLineSkipped(t *testing.T) {
	stream := `not json
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"hi"}}}}
{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn"}}
`
	got := ParseTranscript([]byte(stream))
	if len(got.Entries) != 2 {
		t.Fatalf("got %d entries, want 2: %+v", len(got.Entries), got.Entries)
	}
	if !got.Success {
		t.Error("Success should be true despite the garbled prefix")
	}
}

// TestParseTranscriptEmpty: no bytes in, no entries out, no Success.
func TestParseTranscriptEmpty(t *testing.T) {
	got := ParseTranscript(nil)
	if len(got.Entries) != 0 {
		t.Errorf("entries = %v, want empty", got.Entries)
	}
	if got.Success {
		t.Error("Success must be false for empty stream")
	}
}

// TestParseTranscriptTruncation: feeding more than EntryCap entries flips
// Truncated, but the terminal result is still captured (we keep walking the
// stream past the cap).
func TestParseTranscriptTruncation(t *testing.T) {
	var b strings.Builder
	for i := range EntryCap + 10 {
		// Each tool_call is its own Entry — easiest way to overflow.
		b.WriteString(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"tool_call","toolCallId":"`)
		b.WriteString("t" + strings.Repeat("x", 0))
		// give each its own id by appending the counter
		b.WriteString("id-")
		b.WriteString(itoa(i))
		b.WriteString(`","title":"x"}}}`)
		b.WriteString("\n")
	}
	b.WriteString(`{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn"}}` + "\n")
	got := ParseTranscript([]byte(b.String()))
	if !got.Truncated {
		t.Error("Truncated should be true when entries overflow EntryCap")
	}
	if len(got.Entries) != EntryCap {
		t.Errorf("entries=%d, want EntryCap=%d", len(got.Entries), EntryCap)
	}
	if got.StopReason != "end_turn" {
		t.Error("StopReason lost past the cap")
	}
}

// TestParseTranscriptUpdateBeforeCall: a tool_call_update with no preceding
// tool_call still produces an entry (defensive — the run could be truncated
// at the boundary or use a future ACP shape).
func TestParseTranscriptUpdateBeforeCall(t *testing.T) {
	stream := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"tool_call_update","toolCallId":"orphan","status":"completed","content":[{"type":"content","content":{"type":"text","text":"out"}}]}}}
{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn"}}
`
	got := ParseTranscript([]byte(stream))
	if len(got.Entries) < 1 || got.Entries[0].Kind != EntryToolCall {
		t.Fatalf("orphan update was dropped: %+v", got.Entries)
	}
	if got.Entries[0].Output != "out" {
		t.Errorf("orphan output = %q", got.Entries[0].Output)
	}
}

// TestReadTranscriptMissingFile is a non-error: an in-flight run can have
// no output.json yet, and the page should still render.
func TestReadTranscriptMissingFile(t *testing.T) {
	tmp := t.TempDir()
	got, err := ReadTranscript(tmp)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if len(got.Entries) != 0 {
		t.Errorf("entries = %+v, want empty", got.Entries)
	}
}

// TestReadTranscriptReal parses a recorded output.json and checks that the
// roundtrip produces something usable.
func TestReadTranscriptReal(t *testing.T) {
	tmp := t.TempDir()
	stream := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"hi"}}}}
{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn"}}
`
	if err := os.WriteFile(filepath.Join(tmp, OutputFile), []byte(stream), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := ReadTranscript(tmp)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Success || got.BytesRead != len(stream) {
		t.Errorf("got %+v", got)
	}
}

// TestLastRunningToolPending: a stream that ends on a tool_call still in
// the pending status reports the call as in-flight, and the command parses
// out of the Bash rawInput. This is the "agent was running this when the
// budget ran out" signal used by the timeout/crash escalation note.
func TestLastRunningToolPending(t *testing.T) {
	stream := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"thinking..."}}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"_meta":{"claudeCode":{"toolName":"Bash"}},"toolCallId":"t1","sessionUpdate":"tool_call","rawInput":{"command":"sleep 9000"},"status":"pending","title":"sleep 9000","kind":"execute","content":[]}}}
`
	got := ParseTranscript([]byte(stream))
	e, ok := got.LastRunningTool()
	if !ok {
		t.Fatalf("LastRunningTool ok=false, want true")
	}
	if e.Tool != "Bash" {
		t.Errorf("tool = %q, want Bash", e.Tool)
	}
	if cmd := ToolCommand(e); cmd != "sleep 9000" {
		t.Errorf("ToolCommand = %q, want %q", cmd, "sleep 9000")
	}
}

// TestLastRunningToolCompleted: a stream whose last tool call already
// reached "completed" means no tool was in flight when the stream ended
// (the agent was generating a response after the call finished).
func TestLastRunningToolCompleted(t *testing.T) {
	stream := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"_meta":{"claudeCode":{"toolName":"Bash"}},"toolCallId":"t1","sessionUpdate":"tool_call","rawInput":{"command":"ls"},"status":"pending","title":"ls","kind":"execute","content":[]}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"_meta":{"claudeCode":{"toolName":"Bash"}},"toolCallId":"t1","sessionUpdate":"tool_call_update","status":"completed","content":[{"type":"content","content":{"type":"text","text":"out"}}]}}}
`
	got := ParseTranscript([]byte(stream))
	if _, ok := got.LastRunningTool(); ok {
		t.Errorf("LastRunningTool ok=true, want false (last tool completed)")
	}
}

// TestLastRunningToolNoTools: an agent that never called a tool (only
// thoughts/messages) has nothing in flight, so LastRunningTool reports
// ok=false. Without it, the escalation note would surface a stray entry.
func TestLastRunningToolNoTools(t *testing.T) {
	stream := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"thinking..."}}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"answer"}}}}
`
	got := ParseTranscript([]byte(stream))
	if _, ok := got.LastRunningTool(); ok {
		t.Errorf("LastRunningTool ok=true, want false (no tool calls in stream)")
	}
}

// TestToolCommandFallbackToTitle: non-Bash tools (Read, Edit) have no
// .command field in rawInput, so ToolCommand falls back to the Entry's
// Title — which acpx populates with the path/argument summary.
func TestToolCommandFallbackToTitle(t *testing.T) {
	e := Entry{Tool: "Read", Input: `{"file_path":"/foo/bar.go","limit":40}`, Title: "Read /foo/bar.go"}
	if got := ToolCommand(e); got != "Read /foo/bar.go" {
		t.Errorf("ToolCommand = %q, want %q", got, "Read /foo/bar.go")
	}
}

// itoa is a local minimal stand-in to avoid importing strconv just for tests.
func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	neg := i < 0
	if neg {
		i = -i
	}
	var buf [20]byte
	pos := len(buf)
	for i > 0 {
		pos--
		buf[pos] = byte('0' + i%10)
		i /= 10
	}
	if neg {
		pos--
		buf[pos] = '-'
	}
	return string(buf[pos:])
}

// TestParseTranscriptModel mirrors ParseResult: the effective model is read
// from the session/new response's model-state so the per-run Web UI can show
// which model produced the transcript (issue #975).
func TestParseTranscriptModel(t *testing.T) {
	stream := `{"jsonrpc":"2.0","id":1,"result":{"sessionId":"s1","models":{"currentModelId":"claude-opus-4-8"}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"hi"}}}}
{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn"}}
`
	tr := ParseTranscript([]byte(stream))
	if tr.Model != "claude-opus-4-8" {
		t.Errorf("Model = %q, want claude-opus-4-8", tr.Model)
	}
}

// TestParseTranscriptNoModel asserts a modelless stream leaves Model empty.
func TestParseTranscriptNoModel(t *testing.T) {
	stream := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"hi"}}}}
{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn"}}
`
	tr := ParseTranscript([]byte(stream))
	if tr.Model != "" {
		t.Errorf("Model = %q, want empty", tr.Model)
	}
}
