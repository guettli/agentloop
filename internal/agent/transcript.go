package agent

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

// EntryCap bounds how many entries ParseTranscript retains. Long acpx runs can
// produce thousands of session/update messages; the cap keeps the rendered page
// small while still walking the entire stream to capture the terminal result.
const EntryCap = 2000

// Entry kinds emitted by ParseTranscript.
const (
	EntryAgentMessage = "agent_message"
	EntryAgentThought = "agent_thought"
	EntryUserMessage  = "user_message"
	EntryToolCall     = "tool_call"
	EntryError        = "error"
	EntryResult       = "result"
)

// Entry is one element on the transcript timeline. Tool-call updates are merged
// into the originating Entry (matched by ToolID) so a single Bash invocation
// renders as one collapsible row whose Output grows as updates arrive.
type Entry struct {
	Kind   string
	Text   string
	Tool   string
	Status string
	ToolID string
	Title  string
	Input  string
	Output string
}

// Transcript is the full ordered timeline of one run's output.json.
type Transcript struct {
	Entries []Entry

	// Terminal usage breakdown from the session/prompt result — mirrors the
	// same names on Result. See Result for the semantics of each field
	// (issue #809).
	InputTokens       int
	OutputTokens      int
	CachedReadTokens  int
	CachedWriteTokens int
	TotalTokens       int

	// Live session/update usage_update fields: the context-window position
	// at the end of the run and the last USD cost acpx reported (if any).
	ContextUsed int
	ContextSize int
	CostUSD     float64

	// Model is the effective model id the session bound to, read from the ACP
	// session/new response's model-state (or a `_meta` model hint). Mirrors
	// Result.Model — see there for why this is distinct from the requested
	// --model (issue #975). Empty when the stream carried no model id.
	Model string

	StopReason   string
	ErrorMessage string
	ErrorKind    string
	Success      bool
	Truncated    bool
	BytesRead    int
}

// transcriptMsg is the subset of the ACP JSON-RPC envelope ParseTranscript
// inspects. params.update is left as RawMessage and decoded a second time
// keyed on sessionUpdate so unknown discriminator values do not break parsing.
type transcriptMsg struct {
	Method string `json:"method"`
	Params struct {
		Update json.RawMessage `json:"update"`
	} `json:"params"`
	Result *struct {
		StopReason string          `json:"stopReason"`
		Usage      *usageBreakdown `json:"usage"`
		Models     *modelState     `json:"models"`
		Meta       *modelMeta      `json:"_meta"`
	} `json:"result"`
	Error *struct {
		Message string `json:"message"`
		Data    *struct {
			ErrorKind string `json:"errorKind"`
		} `json:"data"`
	} `json:"error"`
	Meta *modelMeta `json:"_meta"`
}

// updateMsg is the inner session/update payload. content has two distinct
// shapes depending on sessionUpdate — an object for message/thought chunks,
// an array for tool calls — so it stays as RawMessage and is decoded a second
// time at the call site.
type updateMsg struct {
	SessionUpdate string          `json:"sessionUpdate"`
	Content       json.RawMessage `json:"content"`
	ToolCallID    string          `json:"toolCallId"`
	Title         string          `json:"title"`
	Status        string          `json:"status"`
	RawInput      json.RawMessage `json:"rawInput"`
	RawOutput     json.RawMessage `json:"rawOutput"`
	Meta          struct {
		ClaudeCode struct {
			ToolName string `json:"toolName"`
			Model    string `json:"model"`
			ModelID  string `json:"modelId"`
		} `json:"claudeCode"`
		// Usage is populated on usage_update notifications whose sender
		// used the documented envelope; nil otherwise.
		Usage   *usageBreakdown `json:"usage"`
		Model   string          `json:"model"`
		ModelID string          `json:"modelId"`
	} `json:"_meta"`
	// Fields carried by usage_update notifications. See Result for the
	// semantics of each field.
	Used int             `json:"used"`
	Size int             `json:"size"`
	Cost *usageCostField `json:"cost"`
}

// chunkContent is the {type, text} object inside message/thought updates.
type chunkContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// toolContentEntry is one element of a tool_call(_update)'s content array.
type toolContentEntry struct {
	Type    string `json:"type"`
	Content struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
}

// ParseTranscript walks output.json's NDJSON and returns the full ordered
// transcript. Unlike ParseResult, every message, thought and tool call is
// preserved (capped at EntryCap entries to bound page weight; the terminal
// result is still captured even past the cap).
func ParseTranscript(data []byte) Transcript {
	var (
		t      Transcript
		toolIx = make(map[string]int)
	)
	t.BytesRead = len(data)
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 64*1024), 32*1024*1024)

	// pendingMessage holds the in-progress agent_message_chunk text until a
	// non-text event flushes it. Otherwise every chunk becomes its own row,
	// which is unreadable for long final messages.
	var pendingMessage, pendingThought strings.Builder
	flushMessage := func() {
		if pendingMessage.Len() == 0 {
			return
		}
		t.appendEntry(Entry{Kind: EntryAgentMessage, Text: strings.TrimRight(pendingMessage.String(), "\n")})
		pendingMessage.Reset()
	}
	flushThought := func() {
		if pendingThought.Len() == 0 {
			return
		}
		t.appendEntry(Entry{Kind: EntryAgentThought, Text: strings.TrimRight(pendingThought.String(), "\n")})
		pendingThought.Reset()
	}

	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var m transcriptMsg
		if err := json.Unmarshal(line, &m); err != nil {
			continue
		}
		// Effective model — see Result.Model. The session/new response's
		// model-state is authoritative; a `_meta` hint on the result or the
		// top-level message is a fallback. Last non-empty id wins.
		if m.Result != nil {
			if m.Result.Models != nil && m.Result.Models.CurrentModelID != "" {
				t.Model = m.Result.Models.CurrentModelID
			} else if id := m.Result.Meta.model(); id != "" {
				t.Model = id
			}
		}
		if id := m.Meta.model(); id != "" {
			t.Model = id
		}
		if m.Method == "session/update" && len(m.Params.Update) > 0 {
			var u updateMsg
			if err := json.Unmarshal(m.Params.Update, &u); err != nil {
				continue
			}
			for _, v := range []string{u.Meta.Model, u.Meta.ModelID, u.Meta.ClaudeCode.Model, u.Meta.ClaudeCode.ModelID} {
				if v != "" {
					t.Model = v
				}
			}
			switch u.SessionUpdate {
			case "agent_message_chunk":
				flushThought()
				if c, ok := chunkText(u.Content); ok {
					pendingMessage.WriteString(c)
				}
			case "agent_thought_chunk":
				flushMessage()
				if c, ok := chunkText(u.Content); ok {
					pendingThought.WriteString(c)
				}
			case "user_message_chunk":
				flushMessage()
				flushThought()
				if c, ok := chunkText(u.Content); ok {
					t.appendEntry(Entry{Kind: EntryUserMessage, Text: c})
				}
			case "tool_call":
				flushMessage()
				flushThought()
				e := Entry{
					Kind:   EntryToolCall,
					ToolID: u.ToolCallID,
					Tool:   u.Meta.ClaudeCode.ToolName,
					Title:  u.Title,
					Status: u.Status,
					Input:  prettyJSON(u.RawInput),
				}
				if e.Tool == "" {
					e.Tool = u.Title
				}
				if u.ToolCallID != "" {
					if idx, ok := toolIx[u.ToolCallID]; ok {
						// Tool already seen — merge instead of duplicating.
						t.mergeTool(idx, u)
						continue
					}
					if i, ok := t.appendEntryAt(e); ok {
						toolIx[u.ToolCallID] = i
					}
				} else {
					t.appendEntry(e)
				}
			case "usage_update":
				// See ParseResult for the semantics: usage_update is a
				// running notification, so the last value wins. Terminal
				// usage from the prompt result overwrites the token
				// breakdown further down.
				if u.Used != 0 {
					t.ContextUsed = u.Used
				}
				if u.Size != 0 {
					t.ContextSize = u.Size
				}
				if u.Cost != nil && strings.EqualFold(u.Cost.Currency, "USD") && u.Cost.Amount > 0 {
					t.CostUSD = u.Cost.Amount
				}
				if u.Meta.Usage != nil {
					mergeTranscriptUsage(&t, *u.Meta.Usage)
				} else if probe := probeUsage(m.Params.Update); probe != nil {
					mergeTranscriptUsage(&t, *probe)
				}
			case "tool_call_update":
				// Merge into the existing entry if we have one; otherwise the
				// update arrived before its tool_call (or past the cap) and we
				// create a fresh entry so the user still sees the data.
				if idx, ok := toolIx[u.ToolCallID]; ok {
					t.mergeTool(idx, u)
					continue
				}
				flushMessage()
				flushThought()
				e := Entry{
					Kind:   EntryToolCall,
					ToolID: u.ToolCallID,
					Tool:   u.Meta.ClaudeCode.ToolName,
					Title:  u.Title,
					Status: u.Status,
					Input:  prettyJSON(u.RawInput),
					Output: toolOutputText(u),
				}
				if e.Tool == "" {
					e.Tool = u.Title
				}
				if u.ToolCallID != "" {
					if i, ok := t.appendEntryAt(e); ok {
						toolIx[u.ToolCallID] = i
					}
				} else {
					t.appendEntry(e)
				}
			}
		}

		// Terminal result is honoured even after the entry cap fires, so
		// Success/StopReason/Tokens always reflect the whole stream.
		if m.Result != nil && m.Result.StopReason != "" {
			flushMessage()
			flushThought()
			t.StopReason = m.Result.StopReason
			t.Success = t.ErrorMessage == ""
			if m.Result.Usage != nil {
				u := *m.Result.Usage
				t.InputTokens = u.InputTokens
				t.OutputTokens = u.OutputTokens
				t.CachedReadTokens = u.CachedReadTokens
				t.CachedWriteTokens = u.CachedWriteTokens
				t.TotalTokens = u.TotalTokens
			}
			t.appendEntry(Entry{Kind: EntryResult, Text: m.Result.StopReason})
		}
		if m.Error != nil {
			flushMessage()
			flushThought()
			t.ErrorMessage = m.Error.Message
			if m.Error.Data != nil {
				t.ErrorKind = m.Error.Data.ErrorKind
			}
			t.Success = false
			t.appendEntry(Entry{Kind: EntryError, Text: m.Error.Message})
		}
	}
	flushMessage()
	flushThought()
	return t
}

// mergeTranscriptUsage folds a running usage_update's breakdown into the
// transcript. Non-zero fields overwrite an earlier tick's value (the last
// tick wins); zero fields never clobber a non-zero one. Mirrors
// mergeUsageBreakdown on the Result side.
func mergeTranscriptUsage(t *Transcript, u usageBreakdown) {
	if u.InputTokens != 0 {
		t.InputTokens = u.InputTokens
	}
	if u.OutputTokens != 0 {
		t.OutputTokens = u.OutputTokens
	}
	if u.CachedReadTokens != 0 {
		t.CachedReadTokens = u.CachedReadTokens
	}
	if u.CachedWriteTokens != 0 {
		t.CachedWriteTokens = u.CachedWriteTokens
	}
	if u.TotalTokens != 0 {
		t.TotalTokens = u.TotalTokens
	}
}

// appendEntry adds e unless the cap has been reached, in which case the
// Truncated flag is set and the entry is dropped.
func (t *Transcript) appendEntry(e Entry) {
	if len(t.Entries) >= EntryCap {
		t.Truncated = true
		return
	}
	t.Entries = append(t.Entries, e)
}

// appendEntryAt is like appendEntry but returns the index the entry landed at,
// so a later tool_call_update can merge into it. ok=false when the cap has hit.
func (t *Transcript) appendEntryAt(e Entry) (int, bool) {
	if len(t.Entries) >= EntryCap {
		t.Truncated = true
		return 0, false
	}
	idx := len(t.Entries)
	t.Entries = append(t.Entries, e)
	return idx, true
}

// mergeTool folds a tool_call_update into the existing tool-call entry,
// preserving accumulated state so a multi-update tool renders as one row.
func (t *Transcript) mergeTool(idx int, u updateMsg) {
	if idx < 0 || idx >= len(t.Entries) {
		return
	}
	e := &t.Entries[idx]
	if u.Title != "" {
		e.Title = u.Title
	}
	if u.Status != "" {
		e.Status = u.Status
	}
	if u.Meta.ClaudeCode.ToolName != "" {
		e.Tool = u.Meta.ClaudeCode.ToolName
	}
	if len(u.RawInput) > 0 && string(u.RawInput) != "{}" {
		if p := prettyJSON(u.RawInput); p != "" {
			e.Input = p
		}
	}
	if out := toolOutputText(u); out != "" {
		if e.Output == "" {
			e.Output = out
		} else {
			e.Output = e.Output + "\n" + out
		}
	}
}

// toolOutputText concatenates the text bodies inside a tool_call(_update)'s
// content[].content.text array. acpx wraps the agent-visible tool output here
// (typically a single fenced code block) — this is what the user wants to see.
func toolOutputText(u updateMsg) string {
	if len(u.Content) == 0 {
		return ""
	}
	var arr []toolContentEntry
	if err := json.Unmarshal(u.Content, &arr); err != nil {
		return ""
	}
	var b strings.Builder
	for _, c := range arr {
		if c.Type == "content" && c.Content.Type == "text" {
			if b.Len() > 0 {
				b.WriteString("\n")
			}
			b.WriteString(c.Content.Text)
		}
	}
	return b.String()
}

// chunkText decodes the {type:"text", text:"..."} object used by message and
// thought chunks. ok=false when the content is missing or not a text chunk.
func chunkText(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 {
		return "", false
	}
	var c chunkContent
	if err := json.Unmarshal(raw, &c); err != nil {
		return "", false
	}
	if c.Type != "text" {
		return "", false
	}
	return c.Text, true
}

// prettyJSON renders raw JSON with two-space indentation. Empty / "{}" inputs
// yield an empty string so the renderer can omit the section entirely.
func prettyJSON(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "{}" || s == "null" {
		return ""
	}
	var buf bytes.Buffer
	if err := json.Indent(&buf, raw, "", "  "); err != nil {
		return s
	}
	return buf.String()
}

// ReadTranscript reads runDir/OutputFile and parses it. It returns a zero
// Transcript when the file is missing, which lets handlers render an empty
// timeline instead of erroring on a brand-new run directory.
func ReadTranscript(runDir string) (Transcript, error) {
	data, err := os.ReadFile(filepath.Join(runDir, OutputFile))
	if err != nil {
		if os.IsNotExist(err) {
			return Transcript{}, nil
		}
		return Transcript{}, err
	}
	return ParseTranscript(data), nil
}

// LastRunningTool returns the tool call still in flight when the stream
// ended (the command that ran into the timeout / crash). ok=false when the
// agent was generating a response rather than running a tool — the most
// recent tool call already reached a terminal status ("completed" or
// "failed"), or no tool was ever called.
func (t Transcript) LastRunningTool() (Entry, bool) {
	for i := len(t.Entries) - 1; i >= 0; i-- {
		e := t.Entries[i]
		if e.Kind != EntryToolCall {
			continue
		}
		if e.Status == "completed" || e.Status == "failed" {
			return Entry{}, false
		}
		return e, true
	}
	return Entry{}, false
}

// ToolCommand returns the human-readable command line for a tool-call Entry:
// the .command field of Entry.Input for Bash-style invocations, falling back
// to Entry.Title for other tools (Read, Edit, etc.). Returns "" when neither
// is present.
func ToolCommand(e Entry) string {
	if e.Input != "" {
		var m struct {
			Command string `json:"command"`
		}
		if err := json.Unmarshal([]byte(e.Input), &m); err == nil && m.Command != "" {
			return m.Command
		}
	}
	return e.Title
}

// EndState describes what happened at the end of a run's transcript.
// Callers use it to distinguish an empty stream (agent never wrote anything)
// from a mid-response state (agent was generating text) from an in-flight
// tool call (agent was running a tool when the stream ended). Issue #652:
// the first two used to collapse into "the agent was generating a response",
// which was actively misleading when the agent had produced nothing.
type EndState int

const (
	// EndEmpty: the transcript contained no entries and no tokens were
	// consumed — the agent never wrote anything to the stream. This is the
	// "worker died before starting the agent" signature.
	EndEmpty EndState = iota

	// EndGeneratingMsg: the transcript has entries and either no tool was
	// ever called or the last tool call already reached a terminal status,
	// so the agent was generating a response when the stream ended.
	EndGeneratingMsg

	// EndToolRunning: a tool call was still in flight when the stream ended;
	// the returned Entry names it.
	EndToolRunning
)

// LastRunEndState reads runDir/OutputFile and classifies what happened at
// the end of the transcript. See EndState for the semantics of each state.
// The returned Entry is populated only when the state is EndToolRunning.
// A run directory without an output file, or one whose file cannot be read,
// is reported as EndEmpty.
func LastRunEndState(runDir string) (EndState, Entry) {
	t, err := ReadTranscript(runDir)
	if err != nil {
		return EndEmpty, Entry{}
	}
	if len(t.Entries) == 0 && t.OutputTokens == 0 && t.InputTokens == 0 && t.ErrorMessage == "" {
		return EndEmpty, Entry{}
	}
	if e, ok := t.LastRunningTool(); ok {
		return EndToolRunning, e
	}
	return EndGeneratingMsg, Entry{}
}

// LastAssistantMessages returns the trailing assistant messages from runDir's
// output.json, oldest first, capped at the last n. It is the diagnostic the
// loop surfaces in a failure comment so an operator can see what the agent was
// doing when a run was killed: a timeout at the Job deadline stops the stream
// mid-work and leaves no final summary, so the last few narration messages are
// the only on-disk record of how far the run actually got (issue #1197). The
// evidence is already on the PVC — this just lifts it into the comment instead
// of requiring a `kubectl exec` grep of output.json.
//
// Only agent_message entries carrying non-blank text are returned; thoughts,
// tool calls, user messages and the terminal result are skipped. A missing,
// unreadable or message-less transcript yields nil, so callers can append the
// result unconditionally. n <= 0 also yields nil.
func LastAssistantMessages(runDir string, n int) []string {
	if n <= 0 {
		return nil
	}
	t, err := ReadTranscript(runDir)
	if err != nil {
		return nil
	}
	var msgs []string
	for _, e := range t.Entries {
		if e.Kind != EntryAgentMessage {
			continue
		}
		if text := strings.TrimSpace(e.Text); text != "" {
			msgs = append(msgs, text)
		}
	}
	if len(msgs) > n {
		msgs = msgs[len(msgs)-n:]
	}
	return msgs
}
