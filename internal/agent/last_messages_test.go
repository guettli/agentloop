package agent

import (
	"os"
	"path/filepath"
	"testing"
)

// timeoutStream mirrors the shape a run killed at the Job deadline leaves on
// disk (issue #1197): the agent narrates between tool calls, and the stream
// stops mid-tool with no terminal result. Each narration message is flushed
// into its own agent_message entry by the following tool_call / thought, so the
// last few are recoverable even though there is no final summary. An
// agent_thought_chunk is interleaved to confirm thoughts are never returned as
// assistant messages.
const timeoutStream = `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Everything green. "}}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Let me run gofmt, vet, and the full touched-package test sweep."}}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"_meta":{"claudeCode":{"toolName":"Bash"}},"toolCallId":"t1","sessionUpdate":"tool_call","status":"pending","title":"test sweep"}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"toolCallId":"t1","sessionUpdate":"tool_call_update","status":"completed"}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"The only failure across the entire suite is the SPA-bundle test (unrelated to my diff)."}}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"pondering the opt-in path"}}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Let me verify operators can actually set the opt-in."}}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"_meta":{"claudeCode":{"toolName":"Bash"}},"toolCallId":"t2","sessionUpdate":"tool_call","status":"pending","title":"check config path"}}}
`

func writeOutput(t *testing.T, stream string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, OutputFile), []byte(stream), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestLastAssistantMessagesTail returns the trailing assistant messages in
// order, excluding thoughts, tool calls and the terminal result.
func TestLastAssistantMessagesTail(t *testing.T) {
	dir := writeOutput(t, timeoutStream)

	want := []string{
		"Everything green. Let me run gofmt, vet, and the full touched-package test sweep.",
		"The only failure across the entire suite is the SPA-bundle test (unrelated to my diff).",
		"Let me verify operators can actually set the opt-in.",
	}
	got := LastAssistantMessages(dir, 3)
	if len(got) != len(want) {
		t.Fatalf("got %d messages %q, want %d %q", len(got), got, len(want), want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("message %d = %q, want %q", i, got[i], want[i])
		}
	}
}

// TestLastAssistantMessagesCap keeps only the last n messages, so a comment
// never carries the whole narration of a long run.
func TestLastAssistantMessagesCap(t *testing.T) {
	dir := writeOutput(t, timeoutStream)

	got := LastAssistantMessages(dir, 2)
	want := []string{
		"The only failure across the entire suite is the SPA-bundle test (unrelated to my diff).",
		"Let me verify operators can actually set the opt-in.",
	}
	if len(got) != len(want) {
		t.Fatalf("got %d messages %q, want %d", len(got), got, len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("message %d = %q, want %q", i, got[i], want[i])
		}
	}
}

// TestLastAssistantMessagesEmpty returns nil for the shapes callers must be
// able to append unconditionally: a missing run dir, an output file with no
// assistant messages, and a non-positive n.
func TestLastAssistantMessagesEmpty(t *testing.T) {
	t.Run("no output file", func(t *testing.T) {
		if got := LastAssistantMessages(t.TempDir(), 3); got != nil {
			t.Errorf("missing output = %q, want nil", got)
		}
	})
	t.Run("thoughts and tools only", func(t *testing.T) {
		stream := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"thinking"}}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"_meta":{"claudeCode":{"toolName":"Bash"}},"toolCallId":"t1","sessionUpdate":"tool_call","status":"pending","title":"x"}}}
`
		if got := LastAssistantMessages(writeOutput(t, stream), 3); got != nil {
			t.Errorf("no assistant messages = %q, want nil", got)
		}
	})
	t.Run("non-positive n", func(t *testing.T) {
		if got := LastAssistantMessages(writeOutput(t, timeoutStream), 0); got != nil {
			t.Errorf("n=0 = %q, want nil", got)
		}
	})
}
