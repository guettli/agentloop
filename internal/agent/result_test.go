package agent

import "testing"

const successStream = `{"jsonrpc":"2.0","id":"req-1","method":"session/prompt","params":{"sessionId":"s1"}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Hello "}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"world"}}}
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
	stream := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"partial"}}}
{"jsonrpc":"2.0","id":"req-1","error":{"code":-32000,"message":"boom"}}
`
	r := ParseResult([]byte(stream))
	if r.Success {
		t.Error("Success should be false on error")
	}
	if r.ErrorMessage != "boom" {
		t.Errorf("ErrorMessage = %q", r.ErrorMessage)
	}
}

func TestParseResultTruncated(t *testing.T) {
	// Chunks but no terminal result (agent crashed mid-stream).
	stream := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"half"}}}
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
}
