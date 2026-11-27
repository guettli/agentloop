package modelproxy

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"sync"

	"github.com/guettli/agentloop/internal/modelusage"
	"github.com/guettli/agentloop/internal/runstore"
)

// UsageFunc receives the usage of one forwarded Messages response, for the
// run that sent it (#1585 step 4). It is called once per response, after the
// body was passed on or broke off, on the request's goroutine.
type UsageFunc func(ctx context.Context, pc runstore.PodCaller, u modelusage.Usage)

// Limits for what the usage reader holds while the body passes through. An
// SSE line above maxSSELine is a content delta (usage events are a few hundred
// bytes) and is skipped. A non-streamed JSON body above maxJSONBody is not
// parsed; its usage is lost, and the response is still passed on in full.
const (
	maxSSELine  = 64 << 10
	maxJSONBody = 8 << 20
)

// meterUsage wraps the body of a successful /v1/messages response so its
// usage reaches fn once the body was read or closed. Other responses are
// left alone: errors are not billed, and count_tokens and models carry no
// usage.
// base is the upstream's path prefix, which the outgoing request's path
// carries.
func meterUsage(resp *http.Response, base string, fn UsageFunc) {
	if fn == nil || resp.StatusCode != http.StatusOK || resp.Request == nil || resp.Request.URL.Path != base+"/v1/messages" {
		return
	}
	if enc := resp.Header.Get("Content-Encoding"); enc != "" && enc != "identity" {
		// Rewrite drops Accept-Encoding, so the transport decodes the body;
		// a provider that compresses anyway cannot be read here.
		resp.Body = &usageReader{ReadCloser: resp.Body, ctx: resp.Request.Context(), fn: fn, undecodable: true}
		return
	}
	mt, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	resp.Body = &usageReader{ReadCloser: resp.Body, ctx: resp.Request.Context(), fn: fn, stream: mt == "text/event-stream"}
}

// usageReader passes the body through unchanged and reads the usage from the
// bytes going by. For a stream it follows the SSE events: message_start
// carries the model and the input-side counts, message_delta the cumulative
// output count (and, on newer API versions, cumulative input-side counts
// too). For a plain JSON response it parses the body at the end.
type usageReader struct {
	io.ReadCloser
	ctx context.Context
	fn  UsageFunc

	stream      bool
	undecodable bool

	line     []byte // the current SSE line so far
	skipLine bool   // the current line is over maxSSELine
	body     []byte // the JSON body so far
	bodyOver bool

	u        modelusage.Usage
	sawStart bool
	sawDelta bool

	once sync.Once
}

func (r *usageReader) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	if n > 0 && !r.undecodable {
		r.observe(p[:n])
	}
	if err == io.EOF {
		r.finish(true)
	}
	return n, err
}

func (r *usageReader) Close() error {
	err := r.ReadCloser.Close()
	r.finish(false)
	return err
}

func (r *usageReader) observe(b []byte) {
	if !r.stream {
		if r.bodyOver {
			return
		}
		if len(r.body)+len(b) > maxJSONBody {
			r.bodyOver, r.body = true, nil
			return
		}
		r.body = append(r.body, b...)
		return
	}
	for len(b) > 0 {
		i := bytes.IndexByte(b, '\n')
		chunk := b
		if i >= 0 {
			chunk = b[:i]
		}
		if !r.skipLine {
			if len(r.line)+len(chunk) > maxSSELine {
				r.skipLine, r.line = true, r.line[:0]
			} else {
				r.line = append(r.line, chunk...)
			}
		}
		if i < 0 {
			return
		}
		if !r.skipLine {
			r.sseLine(bytes.TrimSuffix(r.line, []byte("\r")))
		}
		r.line, r.skipLine = r.line[:0], false
		b = b[i+1:]
	}
}

// apiUsage is the Messages API's usage object.
type apiUsage struct {
	InputTokens              *int64 `json:"input_tokens"`
	OutputTokens             *int64 `json:"output_tokens"`
	CacheReadInputTokens     *int64 `json:"cache_read_input_tokens"`
	CacheCreationInputTokens *int64 `json:"cache_creation_input_tokens"`
}

// apply sets the counts a has. message_delta's counts are cumulative, so a
// later event replaces an earlier one.
func (a *apiUsage) apply(u *modelusage.Usage) {
	if a == nil {
		return
	}
	set := func(dst *int64, v *int64) {
		if v != nil {
			*dst = *v
		}
	}
	set(&u.InputTokens, a.InputTokens)
	set(&u.OutputTokens, a.OutputTokens)
	set(&u.CacheReadInputTokens, a.CacheReadInputTokens)
	set(&u.CacheCreationInputTokens, a.CacheCreationInputTokens)
}

func (r *usageReader) sseLine(line []byte) {
	data, ok := bytes.CutPrefix(line, []byte("data:"))
	if !ok {
		return
	}
	// Only the two usage events are decoded; content deltas are skipped
	// without parsing.
	if !bytes.Contains(data, []byte(`"message_start"`)) && !bytes.Contains(data, []byte(`"message_delta"`)) {
		return
	}
	var ev struct {
		Type    string `json:"type"`
		Message struct {
			Model string    `json:"model"`
			Usage *apiUsage `json:"usage"`
		} `json:"message"`
		Usage *apiUsage `json:"usage"`
	}
	if json.Unmarshal(bytes.TrimSpace(data), &ev) != nil {
		return
	}
	switch ev.Type {
	case "message_start":
		r.sawStart = true
		r.u.Model = ev.Message.Model
		ev.Message.Usage.apply(&r.u)
	case "message_delta":
		r.sawDelta = true
		ev.Usage.apply(&r.u)
	}
}

// finish reports the usage once. atEOF is false when the body was closed
// before its end (the caller went away, or the stream broke off).
func (r *usageReader) finish(atEOF bool) {
	r.once.Do(func() {
		pc, _ := r.ctx.Value(callerKey{}).(runstore.PodCaller)
		if r.undecodable {
			r.fn(r.ctx, pc, modelusage.Usage{Incomplete: true})
			return
		}
		if !r.stream {
			var msg struct {
				Model string    `json:"model"`
				Usage *apiUsage `json:"usage"`
			}
			if !r.bodyOver && json.Unmarshal(r.body, &msg) == nil {
				r.u.Model = msg.Model
				msg.Usage.apply(&r.u)
			} else {
				r.u.Incomplete = true
			}
			r.body = nil
			if !atEOF {
				r.u.Incomplete = true
			}
			r.fn(r.ctx, pc, r.u)
			return
		}
		r.u.Incomplete = !r.sawStart || !r.sawDelta
		r.fn(r.ctx, pc, r.u)
	})
}
