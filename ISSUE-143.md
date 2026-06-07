## Goal

Add a per-run transcript view to the Web UI so operators can see what the agent did (tool calls, model messages, errors), not only the final message that `ParseResult` extracts today. Make it collapsible so a long run is browsable without scrolling through the raw NDJSON.

This is the on-disk source for everything we need:

- `loop-data/<loop>/issues/<NNNN>.meta/run-<ts>/output.json` — ACP NDJSON (the full transcript).
- `…/prompt.md` — rendered prompt for that run.
- `…/stderr` — acpx stderr.

Today `internal/agent/result.go` walks `output.json` but discards everything except the *last* `agent_message_chunk` run and the terminal `stopReason`/`error` (`internal/agent/result.go:96`-`181`). The plan keeps that path untouched (rate-limit accounting, route token, posted comment all depend on it) and adds a *second* parser that retains every entry in order.

## Concrete steps

### 1. Transcript parser — `internal/agent/transcript.go` (new)

Add a parser that returns the full ordered timeline:

```go
type Entry struct {
    Kind    string   // "user_message" | "agent_message" | "agent_thought" |
                    // "tool_call" | "tool_call_update" | "plan" | "error" | "result"
    Text    string   // for message/thought/error/result.stop_reason
    Tool    string   // tool_call.title or rawInput.name (e.g. "Bash", "Read")
    Status  string   // "pending" | "in_progress" | "completed" | "failed"
    ToolID  string   // toolCallId — used to merge tool_call + tool_call_update
    Input   string   // pretty-printed rawInput (JSON)
    Output  string   // concatenated content[].content.text (tool result/output)
    Locations []string // file locations the tool reported (paths + line numbers)
}

type Transcript struct {
    Entries     []Entry
    InputTokens, OutputTokens int
    StopReason  string
    Error       string
    Truncated   bool   // true if we stopped at the cap (see step 4)
    BytesRead   int    // for the "raw size" footer
}

func ParseTranscript(data []byte) Transcript
func ReadTranscript(runDir string) (Transcript, error)
```

The existing `rpcMsg` covers too little for this — extend the parser with a wider `session/update` discriminator (the ACP set we care about, per `claude-agent-acp` 0.36.1): `agent_message_chunk`, `agent_thought_chunk`, `user_message_chunk`, `tool_call`, `tool_call_update`, `plan`. For `tool_call_update` events sharing a `toolCallId`, merge into the existing entry (status transitions, append output) instead of creating new entries — that way one Bash invocation renders as one collapsible row that grows as updates arrive.

Use `json.RawMessage` for `params.update` and dispatch on `sessionUpdate` rather than enlarging the typed struct, so future ACP fields don't crash parsing.

Reuse the 32 MiB scanner buffer from `ParseResult`. Skip non-JSON lines exactly like `ParseResult` does — we don't want one garbled line to blank the whole transcript.

### 2. Webui data layer — `internal/webui/data.go`

Add:

```go
type RunDetail struct {
    Name       string
    Start      time.Time
    Result     *agent.Result
    Transcript *agent.Transcript
    PromptPath string  // for /raw links
    HasStderr  bool
    HasPrompt  bool
    HasOutput  bool
}

func (d *Data) Run(loopName string, issue int, runName string) (*RunDetail, error)
func (d *Data) RunFile(loopName string, issue int, runName, file string) ([]byte, error)
```

`runName` is the on-disk basename (`run-20260607T120000.000000000Z`). Validate it against `^run-[0-9T.]+Z$` before joining paths to prevent path traversal. `RunFile` only serves a fixed allow-list: `output.json`, `prompt.md`, `stderr` — never an arbitrary filename.

### 3. Routes — `internal/webui/server.go`

```
GET /loop/{name}/issue/{number}/run/{run}            -> handleRun (HTML page)
GET /loop/{name}/issue/{number}/run/{run}/raw/{file} -> handleRunRaw (text/plain, file ∈ allow-list)
```

`handleRun` loads `RunDetail` and renders a new `run.html` template. `handleRunRaw` streams the file with `Content-Type: text/plain; charset=utf-8` and `Content-Disposition: inline`. Both go behind `requireAuth` like the other pages.

### 4. Size guard

`output.json` for a long run can be tens of MB. To keep the page responsive:

- Cap parsed entries at e.g. `transcriptEntryCap = 2000` and set `Truncated = true` when hit. (The terminal `result`/`error` is still captured because we walk the whole file regardless and only stop *adding entries* once the cap is hit.)
- In `run.html`, when `Truncated`, show a banner with a link to the raw file.

This is a hard limit, not a config knob — keep it simple; an operator who needs more can `kubectl cp` or use the raw link.

### 5. Template — `internal/webui/templates/run.html` (new)

Per-run page. Mirror the breadcrumb/layout used by `issue.html`. Sections:

- **Header**: run name, start time, badge (success / incomplete / no output), stop reason, route, token usage.
- **Prompt** (`prompt.md`) — Bootstrap accordion, collapsed by default, with "view raw" link.
- **Transcript** — accordion list. One accordion item per entry:
  - Header line shows kind + a one-line preview (e.g. "Bash · `git status` · completed") so a 200-entry run is still scannable when collapsed.
  - For `tool_call`: header has tool name + status badge + first 80 chars of input; body shows `<pre>` of input and merged output.
  - For `agent_message` / `agent_thought`: header is the first line; body is the full text.
  - For `error` / terminal `result`: rendered in red / green styles matching existing `issue.html`.
- **Stderr** (`stderr`) — accordion, last so it doesn't dominate; link to raw.
- **Footer**: raw `output.json` link, transcript byte size, truncation notice if any.

Use the bootstrap classes already imported by `layout.html`/`issue.html`; no new JS or CDN scripts.

### 6. Link from `issue.html`

In the existing Runs accordion (`internal/webui/templates/issue.html:36`-`80`), add a "View transcript →" link inside each run's body pointing to `/loop/{{$.LoopName}}/issue/{{$.Detail.Number}}/run/{{$run.Name}}`. Leave the existing final-message / stop-reason rendering intact — the issue page stays the at-a-glance summary; the run page is the deep dive.

### 7. Tests

- `internal/agent/transcript_test.go`: feed a captured NDJSON fixture (agent_message_chunk, tool_call + tool_call_update pair, error, terminal result) and assert entry order, merging of updates, truncation, token totals. Also: empty file, garbled middle line, truncated stream (matching the `Crashed` case in `result_test.go`).
- `internal/webui/server_test.go`: add cases for the new routes — 200 with content for a real run, 404 for unknown run, allow-list rejection on `…/raw/agent.lock`, traversal rejection on `run=../..`.
- `internal/webui/data_test.go` (if not present, add): `Run()` against a temp dir mimicking the meta layout.

## Non-goals (call out so the PR stays small)

- **Live streaming.** No SSE / websocket for in-flight runs. The page is request/response; the user reloads.
- **Re-styling the issue page.** Issue page keeps its current shape; transcripts live on their own page.
- **Parser-level filtering (search, jump-to-error).** Possible later, but the bootstrap accordion + browser find is enough for v1.
- **Exposing run files outside the allow-list** (e.g. `agent.lock`, future per-run artifacts). Add them explicitly when needed.

## Risk / things to validate

- ACP message shape for tools is not formally locked down across agents (claude / codex / gemini all use acpx). The parser should tolerate unknown `sessionUpdate` values by recording them as a generic `Entry{Kind: "other"}` rather than dropping, so a new agent doesn't render a blank transcript.
- The 32 MiB scanner buffer is the existing ceiling for one line — keep it; a single ACP message above that is already broken under today's `ParseResult`.
- Confirm against a real `output.json` from this repo's `loop-data/` (if available) before finalizing the entry struct — fixtures should be derived from one, not invented.

## Files touched

- new: `internal/agent/transcript.go`, `internal/agent/transcript_test.go`, `internal/webui/templates/run.html`
- edited: `internal/webui/data.go`, `internal/webui/server.go`, `internal/webui/server_test.go`, `internal/webui/templates/issue.html`
- unchanged: `internal/agent/result.go` (the comment-posting / route / rate-limit path stays exactly as is)
