package loop

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/agent"
)

// timeoutOutputStream is a run killed mid-tool at the Job deadline: the agent
// narrated between tool calls but never wrote a terminal result. The last three
// narration messages are the recoverable record of how far it got (issue #1197).
const timeoutOutputStream = `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Everything green. Let me run the full test sweep."}}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"_meta":{"claudeCode":{"toolName":"Bash"}},"toolCallId":"t1","sessionUpdate":"tool_call","status":"pending","title":"sweep"}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Let me verify operators can set the opt-in."}}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"_meta":{"claudeCode":{"toolName":"Bash"}},"toolCallId":"t2","sessionUpdate":"tool_call","status":"pending","title":"config path"}}}
`

// TestAssistantMessagesNoteRendersTrailingMessages checks the note surfaces the
// last assistant messages as a collapsible blockquote block.
func TestAssistantMessagesNoteRendersTrailingMessages(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, agent.OutputFile), []byte(timeoutOutputStream), 0o644); err != nil {
		t.Fatal(err)
	}
	note := assistantMessagesNote(dir)
	for _, want := range []string{
		"<details><summary>last agent messages before the run was stopped</summary>",
		"> Everything green. Let me run the full test sweep.",
		"> Let me verify operators can set the opt-in.",
		"</details>",
	} {
		if !strings.Contains(note, want) {
			t.Errorf("note missing %q\nnote: %s", want, note)
		}
	}
}

// TestAssistantMessagesNoteEmpty returns "" for the shapes callers append
// unconditionally: an empty run dir and a run with no assistant messages.
func TestAssistantMessagesNoteEmpty(t *testing.T) {
	if got := assistantMessagesNote(""); got != "" {
		t.Errorf("empty runDir = %q, want empty", got)
	}
	if got := assistantMessagesNote(t.TempDir()); got != "" {
		t.Errorf("no output.json = %q, want empty", got)
	}
}

// TestTruncateAssistantMessage keeps the head, marks the cut, and never splits
// a multi-byte rune.
func TestTruncateAssistantMessage(t *testing.T) {
	if got := truncateAssistantMessage("  short  "); got != "short" {
		t.Errorf("short message = %q, want trimmed %q", got, "short")
	}
	long := strings.Repeat("x", assistantTailMaxCharsPerMessage+50)
	got := truncateAssistantMessage(long)
	if !strings.HasSuffix(got, "… (truncated)") {
		t.Errorf("long message not marked truncated: %q", got[len(got)-20:])
	}
	// Ends with a multi-byte rune sequence right at the cut: truncation must
	// not leave an invalid partial rune before the marker.
	multibyte := strings.Repeat("é", assistantTailMaxCharsPerMessage) // 2 bytes each
	if got := truncateAssistantMessage(multibyte); !strings.Contains(got, "… (truncated)") {
		t.Errorf("multibyte truncation dropped marker: %q", got)
	}
}

// TestWatchdogRecordsTimeoutErrorKind: the leader-side watchdog kill of a run
// that ran past its budget records errorKind:"timeout" in run-stats.json — the
// same classification as a mid-flight Job deadline — and surfaces the killed
// run's last assistant messages in the escalation comment (issues #974, #1197).
func TestWatchdogRecordsTimeoutErrorKind(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	r.Repo.Prompts[0].Timeout = 10 * time.Minute
	runDir, err := r.store(1).CreateRun(now().Add(-30 * time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(timeoutOutputStream), 0o644); err != nil {
		t.Fatal(err)
	}
	writeLiveLockAged(t, r.lockPath(1))
	if err := r.store(1).Set(promptKey, "plan"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	stats, ok, err := readRunStats(runDir)
	if err != nil || !ok {
		t.Fatalf("readRunStats(%s) ok=%v err=%v", runDir, ok, err)
	}
	if stats.Success {
		t.Errorf("Success = true, want false")
	}
	if stats.ErrorKind != "timeout" {
		t.Errorf("ErrorKind = %q, want timeout", stats.ErrorKind)
	}
	if len(f.comments[1]) != 1 {
		t.Fatalf("want one escalation comment, got %v", f.comments[1])
	}
	comment := f.comments[1][0]
	if !strings.Contains(comment, "last agent messages before the run was stopped") {
		t.Errorf("comment missing assistant-messages block:\n%s", comment)
	}
	if !strings.Contains(comment, "Let me verify operators can set the opt-in.") {
		t.Errorf("comment missing the last narration message:\n%s", comment)
	}
}

// TestWatchdogRecordsKilledRunUsage pins issue #1439: the watchdog's run-stats
// row for a killed run is built from the run's own stream, so the usage the
// agent reported before the kill is kept, instead of a 0/0 row that reads as
// "never reached the model".
func TestWatchdogRecordsKilledRunUsage(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	r.Repo.Prompts[0].Timeout = 10 * time.Minute
	runDir, err := r.store(1).CreateRun(now().Add(-30 * time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	stream := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"usage_update","used":10000,"size":1000000}}}` + "\n" +
		`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"usage_update","used":28162,"size":1000000,"cost":{"amount":0.144988,"currency":"USD"}}}}` + "\n"
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(stream), 0o644); err != nil {
		t.Fatal(err)
	}
	writeLiveLockAged(t, r.lockPath(1))
	if err := r.store(1).Set(promptKey, "plan"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	stats, ok, err := readRunStats(runDir)
	if err != nil || !ok {
		t.Fatalf("readRunStats(%s) ok=%v err=%v", runDir, ok, err)
	}
	if stats.ErrorKind != "timeout" {
		t.Errorf("ErrorKind = %q, want timeout", stats.ErrorKind)
	}
	if stats.ContextUsed != 28162 || stats.CostUSD != 0.144988 {
		t.Errorf("killed run usage = contextUsed %d costUSD %v, want 28162 and 0.144988", stats.ContextUsed, stats.CostUSD)
	}
}
