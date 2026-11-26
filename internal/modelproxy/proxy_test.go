package modelproxy_test

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/guettli/agentloop/internal/modelproxy"
	"github.com/guettli/agentloop/internal/runstore"
)

const (
	podToken = "pod-token"
	realKey  = "sk-real"
)

func auth(_ context.Context, token string) (runstore.PodCaller, error) {
	if token != podToken {
		return runstore.PodCaller{}, errors.New("unknown token")
	}
	return runstore.PodCaller{Pod: "w-1", Loop: "acme", Issue: 7}, nil
}

type seen struct {
	path, query, apiKey, authz, body string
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
	u, err := url.Parse(up.URL + "/api")
	if err != nil {
		t.Fatal(err)
	}
	h, err := modelproxy.New(modelproxy.Config{Upstream: u, APIKey: realKey, Auth: auth})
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
		b, _ := io.ReadAll(r.Body)
		got <- seen{r.URL.Path, r.URL.RawQuery, r.Header.Get("X-Api-Key"), r.Header.Get("Authorization"), string(b)}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	})
	for _, hdr := range []map[string]string{
		{"Authorization": "Bearer " + podToken},
		{"X-Api-Key": podToken},
	} {
		resp := post(t, px.URL+"/v1/messages?beta=true", hdr, `{"model":"m"}`)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status %d", resp.StatusCode)
		}
		s := <-got
		want := seen{"/api/v1/messages", "beta=true", realKey, "", `{"model":"m"}`}
		if s != want {
			t.Fatalf("upstream saw %+v, want %+v", s, want)
		}
	}
}

func TestStreamsEachEvent(t *testing.T) {
	release := make(chan struct{})
	px, _ := newProxy(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: one\n\n")
		w.(http.Flusher).Flush()
		<-release
		_, _ = io.WriteString(w, "event: two\n\n")
	})
	resp := post(t, px.URL+"/v1/messages", map[string]string{"Authorization": "Bearer " + podToken}, "{}")
	defer func() { _ = resp.Body.Close() }()
	line, err := bufio.NewReader(resp.Body).ReadString('\n')
	close(release) // only after the first event arrived: it was not buffered
	if err != nil || line != "event: one\n" {
		t.Fatalf("first line %q, err %v", line, err)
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
		{"other endpoint", http.MethodPost, "/v1/files", map[string]string{"Authorization": "Bearer " + podToken}, http.StatusNotFound},
		{"wrong method", http.MethodGet, "/v1/messages", map[string]string{"Authorization": "Bearer " + podToken}, http.StatusNotFound},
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
	good, _ := url.Parse("https://api.anthropic.com")
	plain, _ := url.Parse("http://api.anthropic.com")
	rel, _ := url.Parse("/api")
	for name, cfg := range map[string]modelproxy.Config{
		"no upstream": {APIKey: realKey, Auth: auth},
		"relative":    {Upstream: rel, APIKey: realKey, Auth: auth},
		"plain http":  {Upstream: plain, APIKey: realKey, Auth: auth},
		"no key":      {Upstream: good, Auth: auth},
		"no auth":     {Upstream: good, APIKey: realKey},
	} {
		if _, err := modelproxy.New(cfg); err == nil {
			t.Errorf("%s: New succeeded", name)
		}
	}
}
