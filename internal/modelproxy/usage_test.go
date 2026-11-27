package modelproxy_test

import (
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/modelproxy"
	"github.com/guettli/agentloop/internal/modelusage"
	"github.com/guettli/agentloop/internal/runstore"
)

type usageCall struct {
	pc runstore.PodCaller
	u  modelusage.Usage
}

type usageLog struct {
	mu    sync.Mutex
	calls []usageCall
	done  chan struct{}
}

func (l *usageLog) fn(_ context.Context, pc runstore.PodCaller, u modelusage.Usage) {
	l.mu.Lock()
	l.calls = append(l.calls, usageCall{pc, u})
	l.mu.Unlock()
	l.done <- struct{}{}
}

// wait returns the calls once n arrived. The usage is booked when the proxy
// closes the upstream body, which can be just after the client got the last
// byte.
func (l *usageLog) wait(t *testing.T, n int) []usageCall {
	t.Helper()
	for range n {
		select {
		case <-l.done:
		case <-time.After(5 * time.Second):
			t.Fatalf("usage not reported")
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]usageCall(nil), l.calls...)
}

// none checks that nothing was reported within a short wait.
func (l *usageLog) none(t *testing.T) {
	t.Helper()
	select {
	case <-l.done:
		t.Fatalf("usage reported for a response that carries none: %+v", l.calls)
	case <-time.After(200 * time.Millisecond):
	}
}

func newMeteredProxy(t *testing.T, upstream http.HandlerFunc) (*httptest.Server, *usageLog) {
	t.Helper()
	up := httptest.NewTLSServer(upstream)
	t.Cleanup(up.Close)
	log := &usageLog{done: make(chan struct{}, 16)}
	h, err := modelproxy.New(modelproxy.Config{Upstream: up.URL + "/api", APIKey: realKey, Auth: auth, OnUsage: log.fn})
	if err != nil {
		t.Fatal(err)
	}
	modelproxy.SetTransport(h, up.Client().Transport)
	px := httptest.NewServer(h)
	t.Cleanup(px.Close)
	return px, log
}

// sseStream is a Messages stream as Anthropic sends it: message_start with
// the input-side counts, content deltas, message_delta with the cumulative
// output count. The long delta is above the usage reader's line limit.
var sseStream = "event: message_start\r\n" +
	`data: {"type":"message_start","message":{"id":"msg_1","model":"claude-opus-4-5","usage":{"input_tokens":12,"cache_creation_input_tokens":300,"cache_read_input_tokens":4000,"output_tokens":1}}}` + "\r\n\r\n" +
	"event: content_block_delta\n" +
	`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"` + strings.Repeat("x", 70<<10) + `"}}` + "\n\n" +
	"event: content_block_delta\n" +
	// Text that names the usage events must not be taken for one.
	`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"\"message_delta\" \"usage\""}}` + "\n\n" +
	"event: message_delta\n" +
	`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":345}}` + "\n\n" +
	"event: message_stop\n" +
	`data: {"type":"message_stop"}` + "\n\n"

func TestMetersStreamedUsage(t *testing.T) {
	var acceptEncoding string
	px, log := newMeteredProxy(t, func(w http.ResponseWriter, r *http.Request) {
		acceptEncoding = r.Header.Get("Accept-Encoding")
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		// Written in small pieces, so events and lines span reads.
		for i := 0; i < len(sseStream); i += 7 {
			_, _ = io.WriteString(w, sseStream[i:min(i+7, len(sseStream))])
		}
	})
	resp := post(t, px.URL+"/v1/messages", map[string]string{"Authorization": "Bearer " + podToken, "Accept-Encoding": "br"}, `{}`)
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(body) != sseStream {
		t.Fatalf("stream changed on the way through (%d bytes, want %d, err %v)", len(body), len(sseStream), err)
	}
	if acceptEncoding == "br" {
		t.Errorf("the caller's Accept-Encoding reached the provider")
	}
	calls := log.wait(t, 1)
	want := modelusage.Usage{Model: "claude-opus-4-5", InputTokens: 12, OutputTokens: 345,
		CacheReadInputTokens: 4000, CacheCreationInputTokens: 300}
	if calls[0].u != want {
		t.Errorf("usage = %+v, want %+v", calls[0].u, want)
	}
	if calls[0].pc.Loop != "acme" || calls[0].pc.Issue != 7 {
		t.Errorf("usage booked to %+v, want loop acme issue 7", calls[0].pc)
	}
}

func TestMetersCumulativeInputInMessageDelta(t *testing.T) {
	// Newer API versions repeat the input-side counts in message_delta; the
	// last value wins.
	stream := `data: {"type":"message_start","message":{"model":"m","usage":{"input_tokens":5,"output_tokens":1}}}` + "\n\n" +
		`data: {"type":"message_delta","usage":{"input_tokens":9,"output_tokens":20}}` + "\n\n"
	px, log := newMeteredProxy(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, stream)
	})
	resp := post(t, px.URL+"/v1/messages", map[string]string{"Authorization": "Bearer " + podToken}, `{}`)
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if got := log.wait(t, 1)[0].u; got.InputTokens != 9 || got.OutputTokens != 20 || got.Incomplete {
		t.Errorf("usage = %+v, want input 9, output 20, complete", got)
	}
}

func TestMetersGzipFromProvider(t *testing.T) {
	// The transport asked for gzip; the meter and the worker get the decoded
	// stream.
	px, log := newMeteredProxy(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			t.Errorf("transport did not ask for gzip: %q", r.Header.Get("Accept-Encoding"))
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Content-Encoding", "gzip")
		zw := gzip.NewWriter(w)
		_, _ = io.WriteString(zw, sseStream)
		_ = zw.Close()
	})
	resp := post(t, px.URL+"/v1/messages", map[string]string{"Authorization": "Bearer " + podToken}, `{}`)
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(body) != sseStream {
		t.Fatalf("worker did not get the decoded stream")
	}
	if got := log.wait(t, 1)[0].u; got.OutputTokens != 345 || got.Incomplete {
		t.Errorf("usage = %+v, want output 345, complete", got)
	}
}

func TestMetersJSONUsage(t *testing.T) {
	px, log := newMeteredProxy(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"msg_2","type":"message","model":"claude-haiku-4-5","content":[],"usage":{"input_tokens":40,"output_tokens":7,"cache_read_input_tokens":2}}`)
	})
	resp := post(t, px.URL+"/v1/messages", map[string]string{"Authorization": "Bearer " + podToken}, `{}`)
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	want := modelusage.Usage{Model: "claude-haiku-4-5", InputTokens: 40, OutputTokens: 7, CacheReadInputTokens: 2}
	if got := log.wait(t, 1)[0].u; got != want {
		t.Errorf("usage = %+v, want %+v", got, want)
	}
}

func TestMetersBrokenStreamAsIncomplete(t *testing.T) {
	px, log := newMeteredProxy(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"type":"message_start","message":{"model":"m","usage":{"input_tokens":5,"output_tokens":1}}}`+"\n\n")
		w.(http.Flusher).Flush()
		// The provider drops the connection mid-stream.
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_ = conn.Close()
	})
	resp := post(t, px.URL+"/v1/messages", map[string]string{"Authorization": "Bearer " + podToken}, `{}`)
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if got := log.wait(t, 1)[0].u; got.InputTokens != 5 || !got.Incomplete {
		t.Errorf("usage = %+v, want input 5, incomplete", got)
	}
}

func TestDoesNotMeterOtherResponses(t *testing.T) {
	for _, tc := range []struct {
		name, path string
		status     int
	}{
		{"count_tokens", "/v1/messages/count_tokens", http.StatusOK},
		{"rate limited", "/v1/messages", http.StatusTooManyRequests},
		{"overloaded", "/v1/messages", 529},
	} {
		t.Run(tc.name, func(t *testing.T) {
			px, log := newMeteredProxy(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, `{"input_tokens":12,"usage":{"input_tokens":12}}`)
			})
			resp := post(t, px.URL+tc.path, map[string]string{"Authorization": "Bearer " + podToken}, `{}`)
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			log.none(t)
		})
	}
}

func TestMetersOutputAfterCallerHangsUp(t *testing.T) {
	// The worker reads the content and hangs up before message_delta, which
	// carries the output count. The proxy keeps reading the stream for it.
	px, log := newMeteredProxy(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"type":"message_start","message":{"model":"m","usage":{"input_tokens":5,"output_tokens":1}}}`+"\n\n"+
			`data: {"type":"content_block_stop","index":0}`+"\n\n")
		w.(http.Flusher).Flush()
		time.Sleep(300 * time.Millisecond)
		_, _ = io.WriteString(w, `data: {"type":"message_delta","usage":{"output_tokens":5000}}`+"\n\n")
	})
	resp := post(t, px.URL+"/v1/messages", map[string]string{"Authorization": "Bearer " + podToken}, `{}`)
	buf := make([]byte, 1)
	if _, err := resp.Body.Read(buf); err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if got := log.wait(t, 1)[0].u; got.OutputTokens != 5000 || got.Incomplete {
		t.Errorf("usage = %+v, want output 5000, complete", got)
	}
}

func TestMetersKeepsLargestCount(t *testing.T) {
	// A provider that sends 0 for the input-side counts in message_delta must
	// not erase message_start's.
	stream := `data: {"type":"message_start","message":{"model":"m","usage":{"input_tokens":5000,"cache_read_input_tokens":70,"cache_creation_input_tokens":30,"cache_creation":{"ephemeral_5m_input_tokens":10,"ephemeral_1h_input_tokens":20},"output_tokens":1}}}` + "\n\n" +
		`data: {"type":"message_delta","usage":{"input_tokens":0,"cache_read_input_tokens":0,"output_tokens":9,"server_tool_use":{"web_search_requests":2}}}` + "\n\n"
	px, log := newMeteredProxy(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, stream)
	})
	resp := post(t, px.URL+"/v1/messages", map[string]string{"Authorization": "Bearer " + podToken}, `{}`)
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	want := modelusage.Usage{Model: "m", InputTokens: 5000, OutputTokens: 9, CacheReadInputTokens: 70,
		CacheCreationInputTokens: 30, CacheCreation5mInputTokens: 10, CacheCreation1hInputTokens: 20, WebSearchRequests: 2}
	if got := log.wait(t, 1)[0].u; got != want {
		t.Errorf("usage = %+v, want %+v", got, want)
	}
}

func TestRefusesOversizedRequest(t *testing.T) {
	px, log := newMeteredProxy(t, func(w http.ResponseWriter, _ *http.Request) {
		t.Error("an oversized request reached the provider")
	})
	resp := post(t, px.URL+"/v1/messages", map[string]string{"Authorization": "Bearer " + podToken}, strings.Repeat("x", 32<<20+1))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("status %d, want 413", resp.StatusCode)
	}
	log.none(t)
}
