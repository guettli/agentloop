package modelproxy_test

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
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

func TestPassesUpstreamError(t *testing.T) {
	px, _ := newProxy(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusPaymentRequired)
	})
	resp := post(t, px.URL+"/v1/messages", map[string]string{"Authorization": "Bearer " + podToken}, "{}")
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusPaymentRequired {
		t.Fatalf("status %d", resp.StatusCode)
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
