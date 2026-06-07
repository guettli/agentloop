package agent

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Result is the outcome of an agent run, parsed from acpx --format json output
// (raw ACP JSON-RPC messages, one per line).
type Result struct {
	// Success is true when the stream ended with a result and no error.
	Success bool

	// StopReason is the terminal stop reason (e.g. "end_turn"), if any.
	StopReason string

	// ErrorMessage is set when the stream contained a JSON-RPC error.
	ErrorMessage string

	// ErrorKind is the classified error kind from JSON-RPC error.data.errorKind.
	ErrorKind string

	// Text is the concatenated assistant message text (the comment body),
	// with any trailing route marker stripped.
	Text string

	// Route is the token the agent emitted in a trailing
	// "<!-- loop-route: <token> -->" marker, or empty if no marker was found.
	// The loop runner maps this token through the prompt's Routes map to pick
	// the issue's next label (falling back to OutputLabel when unset).
	Route string

	// Crashed reports that the stream looks truncated: at least one JSON-RPC
	// message was parsed, but no terminal session/prompt result (stopReason)
	// and no error message was produced. This is the signature of the agent
	// process dying mid-run (host reboot, OOM, kill -9). Distinct from a clean
	// failure (ErrorMessage set) and from a stream that produced no JSON at
	// all (empty output / agent never started — both stay Success=false but
	// Crashed=false). The loop runner uses it to decide whether to relaunch
	// the run against the same acpx session.
	Crashed bool

	// InputTokens is the number of input tokens consumed by the agent.
	InputTokens int

	// OutputTokens is the number of output tokens consumed by the agent.
	OutputTokens int
}

// routeMarker matches "<!-- loop-route: TOKEN -->" with surrounding whitespace.
// The token allows letters, digits, hyphen and underscore — enough for keys
// like "code-ready" or "needs_design" while ruling out anything that could be
// mistaken for prose.
var routeMarker = regexp.MustCompile(`(?s)\s*<!--\s*loop-route:\s*([A-Za-z0-9_-]+)\s*-->\s*$`)

// rpcMsg is the subset of an ACP JSON-RPC message we care about.
//
// A session/update notification nests the discriminated update under
// params.update (params = {sessionId, update: {sessionUpdate, content, ...}}),
// not directly under params — confirmed against acpx 0.10.0 /
// claude-agent-acp 0.36.1 output.
type rpcMsg struct {
	Method string `json:"method"`
	Params struct {
		Update struct {
			SessionUpdate string `json:"sessionUpdate"`
			Content       struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"update"`
	} `json:"params"`
	Result *struct {
		StopReason string `json:"stopReason"`
		Usage      *struct {
			InputTokens  int `json:"inputTokens"`
			OutputTokens int `json:"outputTokens"`
		} `json:"usage"`
	} `json:"result"`
	Error *struct {
		Message string `json:"message"`
		Data    *struct {
			ErrorKind string `json:"errorKind"`
		} `json:"data"`
	} `json:"error"`
}

// ParseResult parses acpx --format json NDJSON output. A truncated or
// result-less stream (e.g. the agent crashed) yields Success=false.
//
// Text holds only the agent's *final* message: the run of agent_message_chunk
// text that follows the last tool call. The agent narrates as it works
// ("running checks..." → tool call → "checks pass, opening PR..." → tool call
// → final summary), and only the wrap-up summary belongs in the issue comment
// (issue #19). For streams without any tool calls (e.g. a planning run that
// only writes prose) the full concatenation is kept.
func ParseResult(data []byte) Result {
	var (
		res       Result
		text      strings.Builder
		sawResult bool
		sawJSON   bool
	)
	sc := bufio.NewScanner(bytes.NewReader(data))
	// ACP messages (especially agent_message_chunk) can be large.
	sc.Buffer(make([]byte, 0, 64*1024), 32*1024*1024)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var m rpcMsg
		if err := json.Unmarshal(line, &m); err != nil {
			// A non-JSON line means a truncated/garbled stream; it cannot
			// contribute a result, so the run is treated as unsuccessful.
			continue
		}
		sawJSON = true
		if m.Method == "session/update" {
			switch m.Params.Update.SessionUpdate {
			case "agent_message_chunk":
				if m.Params.Update.Content.Type == "text" {
					text.WriteString(m.Params.Update.Content.Text)
				}
			case "tool_call", "tool_call_update":
				// A tool call after some narration means the accumulated
				// text was an interim "working on it" message, not the
				// final summary. Drop it so only chunks following the last
				// tool call survive. Consecutive tool calls with no text
				// between them are a no-op.
				if text.Len() > 0 {
					text.Reset()
				}
			}
		}
		// Only the terminal session/prompt result counts as success. The
		// initialize (id:0) and session/new (id:1) responses also carry a
		// top-level `result`, but only the prompt result carries a stopReason
		// (e.g. "end_turn"). Keying on a non-empty stopReason avoids reporting a
		// run that crashed after session setup but before the prompt finished as
		// successful. See issue #2.
		if m.Result != nil && m.Result.StopReason != "" {
			sawResult = true
			res.StopReason = m.Result.StopReason
			if m.Result.Usage != nil {
				res.InputTokens = m.Result.Usage.InputTokens
				res.OutputTokens = m.Result.Usage.OutputTokens
			}
		}
		if m.Error != nil {
			res.ErrorMessage = m.Error.Message
			if m.Error.Data != nil {
				res.ErrorKind = m.Error.Data.ErrorKind
			}
			if res.ErrorKind == "rate_limit" {
				if email := getClaudeAccount(); email != "" {
					res.ErrorMessage = res.ErrorMessage + " (account: " + email + ")"
				}
			}
		}
	}
	res.Text = strings.TrimSpace(text.String())
	if m := routeMarker.FindStringSubmatchIndex(res.Text); m != nil {
		res.Route = res.Text[m[2]:m[3]]
		res.Text = strings.TrimRight(res.Text[:m[0]], " \t\r\n")
	}
	res.Success = sawResult && res.ErrorMessage == ""
	// "Crashed" = some JSON was produced but the stream never reached a
	// terminal state (no stopReason, no error). An empty stream (no JSON at
	// all) is not Crashed: the agent never started, so there is no session to
	// resume — the loop runner must escalate instead of relaunching.
	res.Crashed = sawJSON && !sawResult && res.ErrorMessage == ""
	return res
}

// ReadResult reads and parses runDir/OutputFile.
func ReadResult(runDir string) (Result, error) {
	data, err := os.ReadFile(filepath.Join(runDir, OutputFile))
	if err != nil {
		return Result{}, err
	}
	return ParseResult(data), nil
}

func getClaudeAccount() string {
	home := os.Getenv("HOME")
	if home == "" {
		return ""
	}
	path := filepath.Join(home, ".claude.json")
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var config struct {
		OauthAccount struct {
			EmailAddress string `json:"emailAddress"`
		} `json:"oauthAccount"`
	}
	if err := json.Unmarshal(data, &config); err != nil {
		return ""
	}
	return config.OauthAccount.EmailAddress
}
