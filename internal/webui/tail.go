package webui

// Live-tail support for an in-flight run on the issue-detail page. The handler
// streams the agent's NDJSON output as Server-Sent Events so the operator can
// watch the run as it happens instead of waiting for the per-run transcript
// page to fill in after the fact (issue #144). It is read-only and shares the
// same on-disk output.json the after-the-fact ParseResult / ParseTranscript
// consume — there is no separate buffer, so the tail is always consistent
// with what the run produced.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/lock"
	"github.com/guettli/agentloop/internal/meta"
)

// Tail tuning. Vars so tests can shorten them without forcing the production
// path to poll aggressively.
var (
	// tailPollInterval is how often the tailer re-stats output.json and the
	// per-issue lock. 250 ms feels live without burning CPU.
	tailPollInterval = 250 * time.Millisecond

	// tailPingInterval bounds how long the connection can sit silent. A keep-
	// alive event every 15 s keeps idle-killing proxies (nginx, cloudflare)
	// from closing the long-lived response.
	tailPingInterval = 15 * time.Second

	// tailReadCap bounds the per-poll read so a pathological writer cannot
	// exhaust memory; complete lines past the cap are picked up on the next
	// poll because the offset only advances past the last '\n' we observed.
	tailReadCap int64 = 4 * 1024 * 1024
)

// sseSender writes one Server-Sent Events frame and flushes the connection.
// data is JSON-marshalled — the client side only ever sees a JSON payload, so
// no per-event ad-hoc escaping.
type sseSender struct {
	w     http.ResponseWriter
	flush func()
}

func (s sseSender) send(event string, data any) error {
	payload, err := json.Marshal(data)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(s.w, "event: %s\ndata: %s\n\n", event, payload); err != nil {
		return err
	}
	s.flush()
	return nil
}

// handleIssueTail serves GET /loop/{name}/issue/{number}/tail as an SSE stream
// of the latest run's output. Sequence:
//
//  1. resolve the issue's meta dir and its latest run dir;
//  2. if there is no run, or the per-issue lock is not live, emit a single
//     "idle" event and close (the regular issue page already shows the result);
//  3. otherwise tail output.json — emitting chunk/thought/tool/result/rpc_error
//     events as classified lines appear — until the lock goes stale, a
//     terminal result is observed, or the client disconnects.
func (s *Server) handleIssueTail(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	n, err := strconv.Atoi(r.PathValue("number"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	metaDir := filepath.Join(s.cfg.Data.DataDir, name, "issues", strconv.Itoa(n)+MetaSuffix)
	if _, err := os.Stat(metaDir); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			http.NotFound(w, r)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming not supported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	// nginx-style reverse proxies buffer text/* by default; this header is
	// the documented opt-out so SSE frames reach the browser as written.
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	sender := sseSender{w: w, flush: flusher.Flush}

	store := meta.New(metaDir)
	runDir, ok2, err := store.LatestRunDir()
	if err != nil || !ok2 {
		_ = sender.send("idle", map[string]string{"reason": "no-run"})
		return
	}
	lockPath := filepath.Join(metaDir, "agent.lock")
	if _, live, _ := lock.IsHeldLive(lockPath); !live {
		_ = sender.send("idle", map[string]string{"reason": "not-running"})
		return
	}

	_ = tailRunOutput(r.Context(), runDir, lockPath, sender.send)
}

// tailRunOutput streams events from runDir/output.json until one of:
//   - a terminal result message is observed -> "end" reason=success;
//   - a JSON-RPC error is observed -> "end" reason=error;
//   - the agent.lock at lockPath stops being live -> "end" reason=crashed
//     (some JSON was parsed) or reason=idle (none was);
//   - ctx is cancelled (client disconnect).
//
// The function only advances its file offset past complete lines, so a half-
// written final line is re-read on the next poll once the writer flushes the
// trailing newline.
func tailRunOutput(ctx context.Context, runDir, lockPath string, send func(string, any) error) error {
	outputPath := filepath.Join(runDir, agent.OutputFile)
	var (
		offset    int64
		sawJSON   bool
		sawResult bool
		sawError  bool
	)
	lastPing := time.Now()

	for {
		newBytes, err := readSince(outputPath, offset)
		if err != nil {
			return err
		}
		if nl := bytes.LastIndexByte(newBytes, '\n'); nl >= 0 {
			offset += int64(nl + 1)
			sc := bufio.NewScanner(bytes.NewReader(newBytes[:nl+1]))
			sc.Buffer(make([]byte, 0, 64*1024), 32*1024*1024)
			for sc.Scan() {
				line := bytes.TrimSpace(sc.Bytes())
				if len(line) == 0 {
					continue
				}
				if err := processTailLine(line, send, &sawJSON, &sawResult, &sawError); err != nil {
					return err
				}
			}
		}

		if sawResult {
			return send("end", map[string]string{"reason": "success"})
		}
		if sawError {
			return send("end", map[string]string{"reason": "error"})
		}
		_, live, _ := lock.IsHeldLive(lockPath)
		if !live {
			reason := "idle"
			if sawJSON {
				// Some JSON appeared but no terminal result — the agent died
				// mid-run. ParseResult labels this case "Crashed"; mirror it.
				reason = "crashed"
			}
			return send("end", map[string]string{"reason": reason})
		}

		select {
		case <-ctx.Done():
			return nil
		case <-time.After(tailPollInterval):
		}
		if time.Since(lastPing) >= tailPingInterval {
			if err := send("ping", struct{}{}); err != nil {
				return err
			}
			lastPing = time.Now()
		}
	}
}

// readSince returns the bytes appended to path since offset, capped at
// tailReadCap. A missing file is treated as empty so the first poll for a
// run whose output.json has not yet been opened is not an error.
func readSince(path string, offset int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	defer func() { _ = f.Close() }()
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return nil, err
	}
	return io.ReadAll(io.LimitReader(f, tailReadCap))
}

// tailMsg is the subset of an ACP JSON-RPC envelope the tailer inspects. It is
// intentionally separate from agent.transcriptMsg so the tailer can stay
// allocation-light and uninterested in tool merges — each line maps to exactly
// one SSE event.
type tailMsg struct {
	Method string `json:"method"`
	Params struct {
		Update struct {
			SessionUpdate string `json:"sessionUpdate"`
			Content       struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
			Title string `json:"title"`
			Meta  struct {
				ClaudeCode struct {
					ToolName string `json:"toolName"`
				} `json:"claudeCode"`
			} `json:"_meta"`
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

// processTailLine classifies one NDJSON line into an SSE event. Garbled lines
// are silently skipped, matching ParseResult — the loop runner sees the same
// stream after the fact and the two views must agree on success.
func processTailLine(line []byte, send func(string, any) error, sawJSON, sawResult, sawError *bool) error {
	var m tailMsg
	if err := json.Unmarshal(line, &m); err != nil {
		return nil
	}
	*sawJSON = true

	if m.Method == "session/update" {
		switch m.Params.Update.SessionUpdate {
		case "agent_message_chunk":
			if m.Params.Update.Content.Type == "text" && m.Params.Update.Content.Text != "" {
				return send("chunk", map[string]string{"text": m.Params.Update.Content.Text})
			}
		case "agent_thought_chunk":
			if m.Params.Update.Content.Type == "text" && m.Params.Update.Content.Text != "" {
				return send("thought", map[string]string{"text": m.Params.Update.Content.Text})
			}
		case "tool_call":
			name := m.Params.Update.Meta.ClaudeCode.ToolName
			title := m.Params.Update.Title
			if name == "" {
				name = title
			}
			return send("tool", map[string]string{"name": name, "title": title})
		}
	}

	if m.Result != nil && m.Result.StopReason != "" {
		*sawResult = true
		in, out := 0, 0
		if m.Result.Usage != nil {
			in, out = m.Result.Usage.InputTokens, m.Result.Usage.OutputTokens
		}
		return send("result", map[string]any{
			"stopReason":   m.Result.StopReason,
			"inputTokens":  in,
			"outputTokens": out,
		})
	}

	if m.Error != nil {
		*sawError = true
		kind := ""
		if m.Error.Data != nil {
			kind = m.Error.Data.ErrorKind
		}
		// "rpc_error" rather than "error" because EventSource fires its built-
		// in "error" event on transport failure; sharing the name would make
		// the client unable to tell the two apart.
		return send("rpc_error", map[string]string{"message": m.Error.Message, "kind": kind})
	}

	return nil
}
