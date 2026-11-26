// Package modelproxy is the daemon's model-provider proxy (issue #1585, #1540
// step 3). Workers send their Messages API requests here instead of to the
// provider. The proxy checks the caller's Pod-bound RunStore token, drops
// whatever credential the caller sent, puts in the real API key and forwards
// the request to the upstream. The API key therefore never enters a worker
// Pod: what a worker holds is bound to its Pod and dies with it.
package modelproxy

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"

	"github.com/guettli/agentloop/internal/runstore"
)

// APIKeyEnv is the daemon environment variable that holds the upstream API
// key. It belongs in agentloop-secrets, which only the leader loads.
const APIKeyEnv = "MODEL_PROXY_API_KEY"

// Config is what the proxy needs. Every field is required.
type Config struct {
	// Upstream is the provider's base URL without /v1, e.g.
	// https://api.anthropic.com or https://openrouter.ai/api. The request path
	// is appended to it.
	Upstream *url.URL
	// APIKey is sent upstream as x-api-key. Anthropic and OpenRouter both take
	// it there (OpenRouter verified 2026-11-26, #1585).
	APIKey string
	// Auth resolves a worker's Pod-bound token to its run. Pass a cached one
	// (runstore.CachePodAuthenticator): a run makes many requests.
	Auth runstore.PodAuthenticator
}

// allowed are the provider endpoints Claude Code uses. Anything else is
// refused, so the key cannot be used for other parts of the provider's API
// (key management, files, batches).
var allowed = map[string]string{
	"/v1/messages":              http.MethodPost,
	"/v1/messages/count_tokens": http.MethodPost,
	"/v1/models":                http.MethodGet,
}

// New returns the proxy handler. It fails when a field of cfg is missing.
func New(cfg Config) (http.Handler, error) {
	if cfg.Upstream == nil || cfg.Upstream.Scheme == "" || cfg.Upstream.Host == "" {
		return nil, errors.New("modelproxy: upstream URL is missing or not absolute")
	}
	if cfg.Upstream.Scheme != "https" {
		return nil, fmt.Errorf("modelproxy: upstream %s must use https: the proxy sends the API key to it", cfg.Upstream)
	}
	if cfg.APIKey == "" {
		return nil, fmt.Errorf("modelproxy: API key is empty (set %s)", APIKeyEnv)
	}
	if cfg.Auth == nil {
		return nil, errors.New("modelproxy: no Pod token authenticator")
	}
	upstream := *cfg.Upstream
	rp := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(&upstream)
			r.Out.Host = upstream.Host
			// The caller's credential is its Pod token. It must not reach the
			// provider, and the provider must not see a second credential.
			r.Out.Header.Del("Authorization")
			r.Out.Header.Del("X-Api-Key")
			r.Out.Header.Del("Cookie")
			r.Out.Header.Set("X-Api-Key", cfg.APIKey)
		},
		// Messages responses are server-sent events; pass every chunk on at
		// once.
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			slog.WarnContext(r.Context(), "model proxy: upstream request failed",
				"component", "modelproxy", "path", r.URL.Path, "err", err)
			writeError(w, http.StatusBadGateway, "api_error", "agentloop model proxy: upstream request failed")
		},
	}
	return &handler{proxy: rp, auth: cfg.Auth, upstream: upstream.String()}, nil
}

type handler struct {
	proxy    *httputil.ReverseProxy
	auth     runstore.PodAuthenticator
	upstream string
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	method, ok := allowed[r.URL.Path]
	if !ok || r.Method != method {
		slog.WarnContext(ctx, "model proxy: refused endpoint",
			"component", "modelproxy", "method", r.Method, "path", r.URL.Path)
		writeError(w, http.StatusNotFound, "not_found_error",
			fmt.Sprintf("agentloop model proxy: %s %s is not forwarded", r.Method, r.URL.Path))
		return
	}
	token := callerToken(r)
	if token == "" {
		writeError(w, http.StatusUnauthorized, "authentication_error",
			"agentloop model proxy: no worker token (send the Pod-bound RunStore token as Authorization: Bearer)")
		return
	}
	pc, err := h.auth(ctx, token)
	if err != nil {
		slog.WarnContext(ctx, "model proxy: rejected worker token", "component", "modelproxy", "err", err)
		writeError(w, http.StatusUnauthorized, "authentication_error", "agentloop model proxy: invalid worker token")
		return
	}
	start := time.Now()
	rec := &statusRecorder{ResponseWriter: w}
	h.proxy.ServeHTTP(rec, r)
	attrs := []any{
		"component", "modelproxy", "loop", pc.Loop, "issue", pc.Issue, "pod", pc.Pod,
		"path", r.URL.Path, "status", rec.code(), "duration", time.Since(start).Round(time.Millisecond),
	}
	if rec.code() >= 400 {
		// 401/403 here means the upstream refused the API key, 402 that the
		// account is out of credit, 429 a rate limit: all operator problems.
		slog.WarnContext(ctx, "model proxy: upstream returned an error", append(attrs, "upstream", h.upstream)...)
		return
	}
	slog.DebugContext(ctx, "model proxy: forwarded", attrs...)
}

// callerToken returns the worker's token. Claude Code sends
// ANTHROPIC_AUTH_TOKEN as "Authorization: Bearer" and ANTHROPIC_API_KEY as
// x-api-key; the worker uses the first, but either carries the Pod token.
func callerToken(r *http.Request) string {
	if t, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok && t != "" {
		return t
	}
	return r.Header.Get("X-Api-Key")
}

// writeError answers in the Messages API's error shape, so Claude Code shows
// the message instead of a parse error.
func writeError(w http.ResponseWriter, code int, typ, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"type":  "error",
		"error": map[string]string{"type": typ, "message": msg},
	})
}

// statusRecorder remembers the status code for the log line. It forwards
// Flush, which the streaming proxy needs.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	if s.status == 0 {
		s.status = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	return s.ResponseWriter.Write(b)
}

func (s *statusRecorder) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }

func (s *statusRecorder) code() int {
	if s.status == 0 {
		return http.StatusOK
	}
	return s.status
}
