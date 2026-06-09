package webui

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/lock"
)

// recordedEvent mirrors one SSE frame for assertion convenience.
type recordedEvent struct {
	name string
	data string
}

// recordingSend returns a send func that appends to events. The closure-shared
// slice avoids threading another return value through tailRunOutput's signature.
func recordingSend(events *[]recordedEvent) func(string, any) error {
	return func(name string, data any) error {
		b, _ := json.Marshal(data)
		*events = append(*events, recordedEvent{name: name, data: string(b)})
		return nil
	}
}

// TestProcessTailLineClassifiesEvents exercises every classification branch in
// processTailLine. Garbled lines and the session/new handshake (a result row
// without stopReason) must be silently dropped — otherwise the front-end gets
// noise that the after-the-fact transcript page would never show.
func TestProcessTailLineClassifiesEvents(t *testing.T) {
	cases := []struct {
		name       string
		line       string
		wantEvent  string
		wantField  string
		wantResult bool
		wantError  bool
	}{
		{
			name:      "agent_message_chunk emits chunk",
			line:      `{"method":"session/update","params":{"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"hello"}}}}`,
			wantEvent: "chunk",
			wantField: `"text":"hello"`,
		},
		{
			name:      "agent_thought_chunk emits thought",
			line:      `{"method":"session/update","params":{"update":{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"thinking"}}}}`,
			wantEvent: "thought",
			wantField: `"text":"thinking"`,
		},
		{
			name:      "tool_call emits tool with claudeCode name",
			line:      `{"method":"session/update","params":{"update":{"sessionUpdate":"tool_call","title":"Run ls","_meta":{"claudeCode":{"toolName":"Bash"}}}}}`,
			wantEvent: "tool",
			wantField: `"name":"Bash"`,
		},
		{
			name:      "tool_call falls back to title when toolName missing",
			line:      `{"method":"session/update","params":{"update":{"sessionUpdate":"tool_call","title":"Run ls"}}}`,
			wantEvent: "tool",
			wantField: `"name":"Run ls"`,
		},
		{
			name:       "result emits result with tokens",
			line:       `{"id":3,"result":{"stopReason":"end_turn","usage":{"inputTokens":11,"outputTokens":22}}}`,
			wantEvent:  "result",
			wantField:  `"stopReason":"end_turn"`,
			wantResult: true,
		},
		{
			name:      "session/new result without stopReason is dropped",
			line:      `{"id":1,"result":{"sessionId":"s1"}}`,
			wantEvent: "",
		},
		{
			name:      "error emits rpc_error",
			line:      `{"id":3,"error":{"message":"boom","data":{"errorKind":"rate_limit"}}}`,
			wantEvent: "rpc_error",
			wantField: `"message":"boom"`,
			wantError: true,
		},
		{
			name:      "garbled JSON is silently skipped",
			line:      `{not json`,
			wantEvent: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var (
				events  []recordedEvent
				sawJSON bool
				sawRes  bool
				sawErr  bool
			)
			send := recordingSend(&events)
			if err := processTailLine([]byte(tc.line), send, &sawJSON, &sawRes, &sawErr); err != nil {
				t.Fatalf("processTailLine: %v", err)
			}
			if tc.wantEvent == "" {
				if len(events) != 0 {
					t.Errorf("expected no events, got %+v", events)
				}
			} else {
				if len(events) != 1 {
					t.Fatalf("expected one event, got %+v", events)
				}
				if events[0].name != tc.wantEvent {
					t.Errorf("event = %q, want %q", events[0].name, tc.wantEvent)
				}
				if tc.wantField != "" && !strings.Contains(events[0].data, tc.wantField) {
					t.Errorf("payload %s does not contain %s", events[0].data, tc.wantField)
				}
			}
			if sawRes != tc.wantResult {
				t.Errorf("sawResult = %v, want %v", sawRes, tc.wantResult)
			}
			if sawErr != tc.wantError {
				t.Errorf("sawError = %v, want %v", sawErr, tc.wantError)
			}
		})
	}
}

// TestTailRunOutputEndsOnTerminalResult writes a realistic stream and points
// the tailer at a lock that is live for the duration of the call. The first
// poll consumes everything; the terminal result short-circuits the loop, so
// the test does not depend on the poll cadence.
func TestTailRunOutputEndsOnTerminalResult(t *testing.T) {
	runDir := t.TempDir()
	stream := strings.Join([]string{
		`{"method":"session/update","params":{"update":{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"plan it"}}}}`,
		`{"method":"session/update","params":{"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"working "}}}}`,
		`{"method":"session/update","params":{"update":{"sessionUpdate":"tool_call","title":"Bash","_meta":{"claudeCode":{"toolName":"Bash"}}}}}`,
		`{"method":"session/update","params":{"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"done."}}}}`,
		`{"id":3,"result":{"stopReason":"end_turn","usage":{"inputTokens":5,"outputTokens":7}}}`,
		``,
	}, "\n")
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(stream), 0o644); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(runDir, "agent.lock")
	if err := lock.Write(lockPath, *liveLockInfo(t)); err != nil {
		t.Fatal(err)
	}

	var events []recordedEvent
	if err := tailRunOutput(context.Background(), runDir, lockPath, recordingSend(&events)); err != nil {
		t.Fatalf("tailRunOutput: %v", err)
	}
	kinds := make([]string, 0, len(events))
	for _, e := range events {
		kinds = append(kinds, e.name)
	}
	want := []string{"thought", "chunk", "tool", "chunk", "result", "end"}
	if strings.Join(kinds, ",") != strings.Join(want, ",") {
		t.Errorf("event kinds = %v, want %v", kinds, want)
	}
	last := events[len(events)-1]
	if last.name != "end" || !strings.Contains(last.data, `"reason":"success"`) {
		t.Errorf("final event = %+v, want end success", last)
	}
}

// TestTailRunOutputEndsCrashedWhenLockGoneMidStream covers the path where the
// agent process died without emitting a terminal result: the lock goes stale,
// the tailer drains what is there and reports "crashed" so the UI can stop
// reconnecting.
func TestTailRunOutputEndsCrashedWhenLockGoneMidStream(t *testing.T) {
	runDir := t.TempDir()
	half := `{"method":"session/update","params":{"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"in flight"}}}}` + "\n"
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(half), 0o644); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(runDir, "agent.lock")
	if err := lock.Write(lockPath, lock.Info{PID: 1, Match: "definitely-not-an-agentloop-binary"}); err != nil {
		t.Fatal(err)
	}

	var events []recordedEvent
	if err := tailRunOutput(context.Background(), runDir, lockPath, recordingSend(&events)); err != nil {
		t.Fatalf("tailRunOutput: %v", err)
	}
	if len(events) < 2 {
		t.Fatalf("expected at least chunk + end, got %v", events)
	}
	last := events[len(events)-1]
	if last.name != "end" || !strings.Contains(last.data, `"reason":"crashed"`) {
		t.Errorf("final event = %+v, want end crashed", last)
	}
}

// TestTailRunOutputEndsIdleWhenNoJSONAndNoLock covers a run dir whose
// output.json is empty and whose lock disappeared before any JSON was written.
// The classifier must say "idle" rather than "crashed" so the client can
// distinguish never-started from died-mid-run.
func TestTailRunOutputEndsIdleWhenNoJSONAndNoLock(t *testing.T) {
	runDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(runDir, "agent.lock")
	if err := lock.Write(lockPath, lock.Info{PID: 1, Match: "nope"}); err != nil {
		t.Fatal(err)
	}
	var events []recordedEvent
	if err := tailRunOutput(context.Background(), runDir, lockPath, recordingSend(&events)); err != nil {
		t.Fatalf("tailRunOutput: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("expected one end event, got %v", events)
	}
	if events[0].name != "end" || !strings.Contains(events[0].data, `"reason":"idle"`) {
		t.Errorf("event = %+v, want end idle", events[0])
	}
}

// TestTailRunOutputRespectsCancelledContext starts a tail against a live lock
// with an empty output file, then cancels the context. The function must
// return promptly without emitting a final event (the client already saw the
// disconnect).
func TestTailRunOutputRespectsCancelledContext(t *testing.T) {
	runDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(runDir, "agent.lock")
	if err := lock.Write(lockPath, *liveLockInfo(t)); err != nil {
		t.Fatal(err)
	}
	// Tighten the poll so the loop notices the cancel quickly.
	prev := tailPollInterval
	tailPollInterval = 5 * time.Millisecond
	t.Cleanup(func() { tailPollInterval = prev })

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- tailRunOutput(ctx, runDir, lockPath, func(string, any) error { return nil })
	}()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("tailRunOutput returned error after cancel: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("tailRunOutput did not return after context cancel")
	}
}

// TestSSESenderEmitsFrame verifies the wire format we promise the EventSource
// client: "event: <name>\ndata: <json>\n\n".
func TestSSESenderEmitsFrame(t *testing.T) {
	w := httptest.NewRecorder()
	s := sseSender{w: w, flush: func() {}}
	if err := s.send("chunk", map[string]string{"text": "hi"}); err != nil {
		t.Fatal(err)
	}
	got := w.Body.String()
	want := "event: chunk\ndata: {\"text\":\"hi\"}\n\n"
	if got != want {
		t.Errorf("frame = %q, want %q", got, want)
	}
}
