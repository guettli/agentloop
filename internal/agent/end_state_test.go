package agent

import (
	"os"
	"path/filepath"
	"testing"
)

// TestLastRunEndStateEmpty covers three shapes of "empty" runs: no run
// directory, no output file inside a real directory, and an empty output
// file. All must classify as EndEmpty so the loop's "worker died before the
// agent wrote anything" path fires — see issue #652.
func TestLastRunEndStateEmpty(t *testing.T) {
	t.Run("no such dir", func(t *testing.T) {
		st, _ := LastRunEndState(filepath.Join(t.TempDir(), "missing"))
		if st != EndEmpty {
			t.Errorf("missing dir = %v, want EndEmpty", st)
		}
	})
	t.Run("no output file", func(t *testing.T) {
		st, _ := LastRunEndState(t.TempDir())
		if st != EndEmpty {
			t.Errorf("no output.json = %v, want EndEmpty", st)
		}
	})
	t.Run("empty output file", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, OutputFile), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		st, _ := LastRunEndState(dir)
		if st != EndEmpty {
			t.Errorf("empty output.json = %v, want EndEmpty", st)
		}
	})
}

// TestLastRunEndStateGeneratingMsg feeds a full successful stream and
// expects EndGeneratingMsg — the terminal event is a session result, not a
// tool call still in flight.
func TestLastRunEndStateGeneratingMsg(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, OutputFile), []byte(successStream), 0o644); err != nil {
		t.Fatal(err)
	}
	st, e := LastRunEndState(dir)
	if st != EndGeneratingMsg {
		t.Errorf("state = %v, want EndGeneratingMsg", st)
	}
	if e.Kind != "" {
		t.Errorf("entry should be zero for EndGeneratingMsg, got %+v", e)
	}
}

// TestLastRunEndStateToolRunning feeds a stream where the last tool call
// never reached a terminal status and expects EndToolRunning plus the
// running tool's Entry — the shape reported to operators when the worker
// dies mid-tool.
func TestLastRunEndStateToolRunning(t *testing.T) {
	stream := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"start"}}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"_meta":{"claudeCode":{"toolName":"Bash"}},"toolCallId":"t1","sessionUpdate":"tool_call","status":"pending","title":"long-running","kind":"execute","content":[]}}}
`
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, OutputFile), []byte(stream), 0o644); err != nil {
		t.Fatal(err)
	}
	st, e := LastRunEndState(dir)
	if st != EndToolRunning {
		t.Fatalf("state = %v, want EndToolRunning", st)
	}
	if e.Kind != EntryToolCall || e.Tool != "Bash" || e.Title != "long-running" {
		t.Errorf("entry = %+v, want the in-flight Bash tool call", e)
	}
}

// TestMergeTranscriptUsageLastNonZeroWins mirrors mergeUsageBreakdown on the
// Result side: a newer non-zero field overwrites the last tick's value, but
// a zero field must never clobber a non-zero one — otherwise a trailing
// usage_update with only "cost" set would wipe token counts.
func TestMergeTranscriptUsageLastNonZeroWins(t *testing.T) {
	tr := &Transcript{}
	mergeTranscriptUsage(tr, usageBreakdown{InputTokens: 10, OutputTokens: 20, TotalTokens: 30, CachedReadTokens: 3, CachedWriteTokens: 4})
	if tr.InputTokens != 10 || tr.OutputTokens != 20 || tr.TotalTokens != 30 {
		t.Fatalf("initial merge dropped fields: %+v", tr)
	}

	// A later update with only OutputTokens should update just that field.
	mergeTranscriptUsage(tr, usageBreakdown{OutputTokens: 25})
	if tr.InputTokens != 10 {
		t.Errorf("InputTokens clobbered: %d", tr.InputTokens)
	}
	if tr.OutputTokens != 25 {
		t.Errorf("OutputTokens not updated: %d", tr.OutputTokens)
	}
	if tr.CachedReadTokens != 3 || tr.CachedWriteTokens != 4 {
		t.Errorf("cached tokens clobbered: %+v", tr)
	}
}
