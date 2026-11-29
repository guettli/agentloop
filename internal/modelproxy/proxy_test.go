package modelproxy_test

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/modelproxy"
	"github.com/guettli/agentloop/internal/runstore"
)

const (
	podToken = "pod-token"
	realKey  = "sk-real"
	// transientToken makes auth fail without a verdict (apiserver down).
	transientToken = "pod-token-apiserver-down"
)

func auth(_ context.Context, token string) (runstore.PodCaller, error) {
	if token == transientToken {
		return runstore.PodCaller{}, errors.New("apiserver unreachable")
	}
	if token != podToken {
		return runstore.PodCaller{}, runstore.Rejected("unknown token")
	}
	return runstore.PodCaller{Pod: "w-1", Loop: "acme", Issue: 7}, nil
}

type seen struct {
	path, rawPath, query, apiKey, authz, cookie, upgrade, body string
}

func record(r *http.Request) seen {
	b, _ := io.ReadAll(r.Body)
	return seen{r.URL.Path, r.URL.RawPath, r.URL.RawQuery, r.Header.Get("X-Api-Key"), r.Header.Get("Authorization"),
		r.Header.Get("Cookie"), r.Header.Get("Upgrade"), string(b)}
}

// newProxy starts a TLS upstream under /api and a proxy in front of it.
func newProxy(t *testing.T, upstream http.HandlerFunc) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		upstream(w, r)
	}))
	t.Cleanup(up.Close)
	h, err := modelproxy.New(modelproxy.Config{Upstream: up.URL + "/api", APIKey: realKey, Auth: auth})
	if err != nil {
		t.Fatal(err)
	}
	modelproxy.SetTransport(h, up.Client().Transport)
	px := httptest.NewServer(h)
	t.Cleanup(px.Close)
	return px, &hits
}

func post(t *testing.T, url string, hdr map[string]string, body string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestForwardsWithRealKey(t *testing.T) {
	got := make(chan seen, 1)
	px, _ := newProxy(t, func(w http.ResponseWriter, r *http.Request) {
		got <- record(r)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	})
	for _, c := range []struct {
		path string
		hdr  map[string]string
	}{
		{"/v1/messages?beta=true", map[string]string{"Authorization": "Bearer " + podToken}},
		{"/v1/messages?beta=true", map[string]string{"X-Api-Key": podToken, "Cookie": "a=b", "Connection": "Upgrade", "Upgrade": "websocket"}},
		// An encoded spelling of an allowed path goes upstream in plain form.
		{"/v1/%6Dessages?beta=true", map[string]string{"Authorization": "Bearer " + podToken}},
	} {
		resp := post(t, px.URL+c.path, c.hdr, `{"model":"m"}`)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: status %d", c.path, resp.StatusCode)
		}
		s := <-got
		want := seen{path: "/api/v1/messages", query: "beta=true", apiKey: realKey, body: `{"model":"m"}`}
		if s != want {
			t.Fatalf("upstream saw %+v, want %+v", s, want)
		}
	}
}

// TestStreamsEachChunk proves the proxy does not hold a chunk back: the
// upstream sends the second chunk only after the client read the first. The
// content type is not text/event-stream on purpose, which ReverseProxy would
// flush anyway; this tests FlushInterval and the recorder's Unwrap.
func TestStreamsEachChunk(t *testing.T) {
	for _, ct := range []string{"text/event-stream", "application/octet-stream"} {
		t.Run(ct, func(t *testing.T) {
			release := make(chan struct{})
			px, _ := newProxy(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", ct)
				_, _ = io.WriteString(w, "event: one\n\n")
				w.(http.Flusher).Flush()
				<-release
				_, _ = io.WriteString(w, "event: two\n\n")
			})
			defer close(release)
			type result struct {
				line string
				err  error
			}
			// The request runs in a goroutine: a buffering proxy holds back
			// even the response headers, so Do itself would block.
			first := make(chan result, 1)
			go func() {
				req, _ := http.NewRequest(http.MethodPost, px.URL+"/v1/messages", strings.NewReader("{}"))
				req.Header.Set("Authorization", "Bearer "+podToken)
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					first <- result{err: err}
					return
				}
				defer func() { _ = resp.Body.Close() }()
				line, err := bufio.NewReader(resp.Body).ReadString('\n')
				first <- result{line, err}
			}()
			select {
			case r := <-first:
				if r.err != nil || r.line != "event: one\n" {
					t.Fatalf("first line %q, err %v", r.line, r.err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("first chunk did not arrive: the proxy buffers the response")
			}
		})
	}
}

func TestRefusesWithoutUpstreamCall(t *testing.T) {
	px, hits := newProxy(t, func(http.ResponseWriter, *http.Request) {})
	cases := []struct {
		name, method, path string
		hdr                map[string]string
		want               int
	}{
		{"no token", http.MethodPost, "/v1/messages", nil, http.StatusUnauthorized},
		{"wrong token", http.MethodPost, "/v1/messages", map[string]string{"Authorization": "Bearer nope"}, http.StatusUnauthorized},
		{"unverified token", http.MethodPost, "/v1/messages", map[string]string{"Authorization": "Bearer " + transientToken}, http.StatusServiceUnavailable},
		{"other endpoint", http.MethodPost, "/v1/files", map[string]string{"Authorization": "Bearer " + podToken}, http.StatusNotFound},
		{"wrong method", http.MethodGet, "/v1/messages", map[string]string{"Authorization": "Bearer " + podToken}, http.StatusNotFound},
		{"double slash", http.MethodPost, "//v1/messages", map[string]string{"Authorization": "Bearer " + podToken}, http.StatusNotFound},
		{"path escape", http.MethodPost, "/v1/messages/../organizations", map[string]string{"Authorization": "Bearer " + podToken}, http.StatusNotFound},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req, _ := http.NewRequest(c.method, px.URL+c.path, nil)
			for k, v := range c.hdr {
				req.Header.Set(k, v)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != c.want {
				t.Fatalf("status %d, want %d", resp.StatusCode, c.want)
			}
		})
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("upstream got %d requests, want 0", n)
	}
}

// TestUnverifiedTokenIsRetryable: when the token cannot be checked, the
// answer is a 503 Claude Code retries (Retry-After, x-should-retry), not the
// 401 it reports as an auth failure (#1591). Not overloaded_error: that
// counts toward Claude Code's short "repeated 529" limit.
func TestUnverifiedTokenIsRetryable(t *testing.T) {
	px, hits := newProxy(t, func(http.ResponseWriter, *http.Request) {})
	resp := post(t, px.URL+"/v1/messages", map[string]string{"Authorization": "Bearer " + transientToken}, "{}")
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status %d, want 503", resp.StatusCode)
	}
	if got := resp.Header.Get("Retry-After"); got != "5" {
		t.Errorf("Retry-After %q, want 5", got)
	}
	if got := resp.Header.Get("X-Should-Retry"); got != "true" {
		t.Errorf("X-Should-Retry %q, want true", got)
	}
	if !strings.Contains(string(body), `"api_error"`) || strings.Contains(string(body), "overloaded") {
		t.Errorf("body %s, want an api_error", body)
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("upstream got %d requests, want 0", n)
	}
}

// TestMarksProviderRefusal: a provider refusal of the key (401, a 403 about
// authentication or permission) or a 402 reaches the agent with the status
// kept and a marker the leader classifies on, without the provider's own body
// (#1591). Other errors, including a 403 about one request's content, pass
// through unchanged.
func TestMarksProviderRefusal(t *testing.T) {
	errBody := func(typ, msg string) string {
		return `{"type":"error","error":{"type":"` + typ + `","message":"` + msg + `"}}`
	}
	cases := []struct {
		name     string
		status   int
		body     string
		gzipped  bool
		wantBody string // substring; "" means the upstream body unchanged (decoded: the transport asked for the gzip itself)
	}{
		{"401", http.StatusUnauthorized, errBody("authentication_error", "provider says no"), false, modelproxy.ProviderAuthMarker},
		{"403 permission", http.StatusForbidden, errBody("permission_error", "provider says no"), false, modelproxy.ProviderAuthMarker},
		{"403 moderation", http.StatusForbidden, errBody("permission_error", "provider says no: input was flagged"), false, ""},
		{"403 other", http.StatusForbidden, errBody("forbidden", "provider says no: region blocked"), false, ""},
		{"403 not json", http.StatusForbidden, "provider says no", false, ""},
		{"402", http.StatusPaymentRequired, errBody("x", "provider says no"), false, modelproxy.ProviderCreditMarker},
		{"402 gzip", http.StatusPaymentRequired, errBody("x", "provider says no"), true, modelproxy.ProviderCreditMarker},
		{"403 gzip moderation", http.StatusForbidden, errBody("permission_error", "provider says no: flagged"), true, ""},
		{"429", http.StatusTooManyRequests, errBody("rate_limit_error", "provider says no"), false, ""},
		{"500", http.StatusInternalServerError, errBody("api_error", "provider says no"), false, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var sent []byte
			px, _ := newProxy(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				sent = []byte(c.body)
				if c.gzipped {
					var buf bytes.Buffer
					zw := gzip.NewWriter(&buf)
					_, _ = zw.Write([]byte(c.body))
					_ = zw.Close()
					sent = buf.Bytes()
					w.Header().Set("Content-Encoding", "gzip")
				}
				w.WriteHeader(c.status)
				_, _ = w.Write(sent)
			})
			req, _ := http.NewRequest(http.MethodPost, px.URL+"/v1/messages", strings.NewReader("{}"))
			req.Header.Set("Authorization", "Bearer "+podToken)
			// Ask for gzip explicitly, so the client does not decompress
			// behind the test's back: the proxy drops it, and the worker gets
			// the body decoded.
			req.Header.Set("Accept-Encoding", "gzip")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if err != nil {
				t.Fatalf("read body: %v", err)
			}
			if resp.StatusCode != c.status {
				t.Fatalf("status %d, want %d", resp.StatusCode, c.status)
			}
			if c.wantBody == "" {
				if string(body) != c.body {
					t.Fatalf("body %q, want the upstream body unchanged", body)
				}
				return
			}
			if !strings.Contains(string(body), c.wantBody) {
				t.Fatalf("body %s, want it to contain %q", body, c.wantBody)
			}
			if strings.Contains(string(body), "provider says no") {
				t.Fatalf("body %s carries the provider's own body", body)
			}
			if enc := resp.Header.Get("Content-Encoding"); enc != "" {
				t.Fatalf("Content-Encoding %q on a rewritten body", enc)
			}
		})
	}
}

// TestProviderRefusalLogHidesKey: a provider that echoes the key in its
// error message does not get it into the daemon log.
func TestProviderRefusalLogHidesKey(t *testing.T) {
	// The proxy logs its result line after the response is sent, so the
	// buffer is written while the test reads it.
	buf := &lockedBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	px, _ := newProxy(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"type":"error","error":{"type":"authentication_error","message":"bad key ` + realKey + `"}}`))
	})
	resp := post(t, px.URL+"/v1/messages", map[string]string{"Authorization": "Bearer " + podToken}, "{}")
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	out := buf.String()
	if strings.Contains(out, realKey) {
		t.Fatalf("log contains the key: %s", out)
	}
	if !strings.Contains(out, "provider refused the key") || !strings.Contains(out, "issue=7") {
		t.Fatalf("log %s: want the refusal line with the caller's issue", out)
	}
}

func TestKeyFingerprint(t *testing.T) {
	if modelproxy.KeyFingerprint("") != "" {
		t.Error("empty key has a fingerprint")
	}
	a, b := modelproxy.KeyFingerprint("sk-a"), modelproxy.KeyFingerprint("sk-b")
	if a == "" || a == b || a != modelproxy.KeyFingerprint("sk-a") {
		t.Errorf("fingerprints %q %q: want stable and distinct", a, b)
	}
	if strings.Contains(a, "sk-a") {
		t.Error("fingerprint contains the key")
	}
}

func TestNewRejectsIncompleteConfig(t *testing.T) {
	const good = "https://api.anthropic.com"
	for name, cfg := range map[string]modelproxy.Config{
		"no upstream": {APIKey: realKey, Auth: auth},
		"no key":      {Upstream: good, Auth: auth},
		"no auth":     {Upstream: good, APIKey: realKey},
	} {
		if _, err := modelproxy.New(cfg); err == nil {
			t.Errorf("%s: New succeeded", name)
		}
	}
}

func TestParseUpstream(t *testing.T) {
	for raw, wantPath := range map[string]string{
		"https://api.anthropic.com":  "",
		"https://openrouter.ai/api":  "/api",
		"https://openrouter.ai/api/": "/api",
		"https://api.anthropic.com/": "",
	} {
		u, err := modelproxy.ParseUpstream(raw)
		if err != nil || u.Path != wantPath {
			t.Errorf("%s: got %v, %v; want path %q", raw, u, err, wantPath)
		}
	}
	for _, raw := range []string{
		"", "/api", "http://api.anthropic.com", "https://u:p@api.anthropic.com",
		"https://api.anthropic.com?x=1", "https://api.anthropic.com#f",
		"https://openrouter.ai/api/v1", "https://api.anthropic.com/v1/",
	} {
		if _, err := modelproxy.ParseUpstream(raw); err == nil {
			t.Errorf("%q: accepted", raw)
		}
	}
}

// lockedBuffer is a bytes.Buffer safe for concurrent Write and String.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
