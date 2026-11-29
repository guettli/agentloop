// Package modelproxy is the daemon's model-provider proxy (issue #1585, #1540
// step 3). Workers send their Messages API requests here instead of to the
// provider. The proxy checks the caller's Pod-bound RunStore token, drops
// whatever credential the caller sent, puts in the real API key and forwards
// the request to the upstream. The API key therefore never enters a worker
// Pod: what a worker holds is bound to its Pod and dies with it.
package modelproxy

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/guettli/agentloop/internal/runstore"
)

// APIKeyEnv is the daemon environment variable that holds the upstream API
// key. It belongs in agentloop-secrets, which only the leader loads.
const APIKeyEnv = "MODEL_PROXY_API_KEY"

// Markers the proxy puts into the error message of a provider refusal, so
// the leader can tell "the provider refused the daemon's key" from a signed-out
// Claude subscription (#1591). They are a contract with internal/loop's
// classifier; change both together.
const (
	ProviderAuthMarker   = "agentloop model proxy: the provider refused MODEL_PROXY_API_KEY"
	ProviderCreditMarker = "agentloop model proxy: the provider reports no credit for MODEL_PROXY_API_KEY"
)

// The proxy's own 401 answers, for a worker token it refused. They are not a
// provider refusal; the leader must not treat them as one (#1591).
const (
	NoWorkerTokenMessage      = "agentloop model proxy: no worker token"
	InvalidWorkerTokenMessage = "agentloop model proxy: invalid worker token"
)

// KeyFingerprint is a short digest of key, to tell whether the key changed
// without storing it. Empty for an empty key.
func KeyFingerprint(key string) string {
	if key == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:8])
}

// Config is what the proxy needs. Every field is required except OnUsage.
type Config struct {
	// Upstream is the provider's base URL without /v1, e.g.
	// https://api.anthropic.com or https://openrouter.ai/api. The request path
	// is appended to it. See ParseUpstream.
	Upstream string
	// APIKey is sent upstream as x-api-key. Anthropic and OpenRouter both take
	// it there (OpenRouter verified 2026-11-26, #1585).
	APIKey string
	// Auth resolves a worker's Pod-bound token to its run. Pass a cached one
	// (runstore.CachePodAuthenticator): a run makes many requests.
	Auth runstore.PodAuthenticator
	// OnUsage, if set, receives the token usage of every successful
	// /v1/messages response (#1585 step 4).
	OnUsage UsageFunc
}

// allowed are the provider endpoints Claude Code uses. Anything else is
// refused, so the key cannot be used for other parts of the provider's API
// (key management, files, batches).
var allowed = map[string]string{
	"/v1/messages":              http.MethodPost,
	"/v1/messages/count_tokens": http.MethodPost,
	"/v1/models":                http.MethodGet,
}

// ParseUpstream parses and checks an upstream base URL: absolute https, no
// user info, query or fragment, and not ending in /v1 (the request path
// already starts with /v1).
func ParseUpstream(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("modelproxy: upstream: %w", err)
	}
	if u.Scheme != "https" || u.Host == "" {
		return nil, fmt.Errorf("modelproxy: upstream %q must be an absolute https URL: the proxy sends the API key to it", u.Redacted())
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("modelproxy: upstream %q must not carry user info, a query or a fragment", u.Redacted())
	}
	u.Path = strings.TrimSuffix(u.Path, "/")
	if strings.HasSuffix(u.Path, "/v1") {
		return nil, fmt.Errorf("modelproxy: upstream %q ends in /v1; give the base URL without it (the request path starts with /v1)", u.Redacted())
	}
	return u, nil
}

// New returns the proxy handler. It fails when a field of cfg is missing.
func New(cfg Config) (http.Handler, error) {
	upstream, err := ParseUpstream(cfg.Upstream)
	if err != nil {
		return nil, err
	}
	if cfg.APIKey == "" {
		return nil, fmt.Errorf("modelproxy: API key is empty (set %s)", APIKeyEnv)
	}
	if cfg.Auth == nil {
		return nil, errors.New("modelproxy: no Pod token authenticator")
	}
	rp := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(upstream)
			// Send the allowed path in its plain spelling (ServeHTTP matched
			// the decoded path), never an encoded variant the caller chose.
			r.Out.URL.Path = upstream.Path + r.In.URL.Path
			r.Out.URL.RawPath = ""
			r.Out.Host = upstream.Host
			// The Messages API is plain request/response; never open a tunnel
			// that carries the key.
			r.Out.Header.Del("Upgrade")
			// Without the caller's Accept-Encoding the transport asks for gzip
			// itself and hands on the decoded body, which the usage meter and
			// the refusal check can read. The hop to the worker is in-cluster.
			r.Out.Header.Del("Accept-Encoding")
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
		ModifyResponse: func(resp *http.Response) error {
			if err := markProviderRefusal(resp, upstream.Host, cfg.APIKey); err != nil {
				return err
			}
			meterUsage(resp, upstream.Path, cfg.OnUsage)
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if errors.Is(err, context.Canceled) {
				// The agent hung up (e.g. it cancelled the turn); nobody reads
				// an answer.
				slog.DebugContext(r.Context(), "model proxy: caller went away", "component", "modelproxy", "path", r.URL.Path)
				w.WriteHeader(statusClientClosed)
				return
			}
			slog.WarnContext(r.Context(), "model proxy: upstream request failed",
				"component", "modelproxy", "path", r.URL.Path, "err", err)
			writeError(w, http.StatusBadGateway, "api_error", "agentloop model proxy: upstream request failed")
		},
	}
	return &handler{proxy: rp, auth: cfg.Auth, upstream: upstream.Redacted()}, nil
}

type handler struct {
	proxy    *httputil.ReverseProxy
	auth     runstore.PodAuthenticator
	upstream string
}

// maxRequestBody is the Messages API's own request size limit (32 MB).
const maxRequestBody = 32 << 20

// statusClientClosed is nginx's code for "client closed the request". It is
// only logged; the caller is gone.
const statusClientClosed = 499

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	// Authenticate first: an unauthenticated caller learns nothing about the
	// endpoints and cannot fill the log with WARN lines.
	token := callerToken(r)
	if token == "" {
		writeError(w, http.StatusUnauthorized, "authentication_error",
			NoWorkerTokenMessage+" (send the Pod-bound RunStore token as Authorization: Bearer)")
		return
	}
	pc, err := h.auth(ctx, token)
	if runstore.IsRejected(err) {
		slog.WarnContext(ctx, "model proxy: rejected worker token", "component", "modelproxy", "err", err)
		writeError(w, http.StatusUnauthorized, "authentication_error", InvalidWorkerTokenMessage)
		return
	}
	if err != nil {
		// No verdict (apiserver down, timeout). A 401 would be reported as
		// an auth failure, so a blip must not look like a bad token (#1591).
		// A plain 503 api_error takes Claude Code's normal 5xx retry budget;
		// overloaded_error would count toward its much shorter "repeated
		// 529" limit. x-should-retry asks the client to retry outright.
		slog.WarnContext(ctx, "model proxy: could not verify worker token", "component", "modelproxy", "err", err)
		w.Header().Set("Retry-After", "5")
		w.Header().Set("X-Should-Retry", "true")
		writeError(w, http.StatusServiceUnavailable, "api_error",
			"agentloop model proxy: cannot verify the worker token right now; retry")
		return
	}
	method, ok := allowed[r.URL.Path]
	if !ok || r.Method != method {
		slog.WarnContext(ctx, "model proxy: refused endpoint", "component", "modelproxy",
			"loop", pc.Loop, "issue", pc.Issue, "pod", pc.Pod, "method", r.Method, "path", r.URL.Path)
		writeError(w, http.StatusNotFound, "not_found_error",
			fmt.Sprintf("agentloop model proxy: %s %s is not forwarded", r.Method, r.URL.Path))
		return
	}
	// ModifyResponse logs provider refusals with the caller's run, and the
	// usage meter books the tokens to it.
	//
	// The upstream request outlives the caller by drainWait: a caller that
	// hangs up after the content but before message_delta (the event with
	// the output count) would otherwise get its output unmetered. The meter
	// reads the rest of the stream in that window (see usageReader.Close).
	upCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	stop := context.AfterFunc(ctx, func() { time.AfterFunc(drainWait, cancel) })
	defer stop()
	upCtx = context.WithValue(upCtx, callerKey{}, pc)
	upCtx = context.WithValue(upCtx, cancelKey{}, cancel)
	// The body is read here, so the upstream request no longer reads from
	// the caller's connection: when the caller hangs up, the transport would
	// otherwise fail on that read and close the upstream connection, and with
	// it the drain.
	body, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBody+1))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "agentloop model proxy: cannot read the request body")
		return
	}
	if len(body) > maxRequestBody {
		writeError(w, http.StatusRequestEntityTooLarge, "request_too_large",
			fmt.Sprintf("agentloop model proxy: request body over %d bytes", maxRequestBody))
		return
	}
	r = r.WithContext(upCtx)
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.ContentLength = int64(len(body))
	r.TransferEncoding = nil
	start := time.Now()
	rec := &statusRecorder{ResponseWriter: w}
	// Deferred, so a stream that breaks mid-way (ReverseProxy then panics
	// with http.ErrAbortHandler) still leaves a line.
	defer func() {
		aborted := recover()
		h.logResult(ctx, pc, r.URL.Path, rec.code(), time.Since(start), aborted != nil)
		if aborted != nil {
			panic(aborted)
		}
	}()
	h.proxy.ServeHTTP(rec, r)
}

func (h *handler) logResult(ctx context.Context, pc runstore.PodCaller, path string, code int, d time.Duration, aborted bool) {
	attrs := []any{
		"component", "modelproxy", "loop", pc.Loop, "issue", pc.Issue, "pod", pc.Pod,
		"path", path, "status", code, "duration", d.Round(time.Millisecond),
	}
	switch {
	case aborted:
		slog.WarnContext(ctx, "model proxy: response broke off", append(attrs, "upstream", h.upstream)...)
	case code == statusClientClosed:
		slog.DebugContext(ctx, "model proxy: caller went away", attrs...)
	case code >= 400:
		// 401/403 here means the upstream refused the API key, 402 that the
		// account is out of credit, 429 a rate limit: all operator problems.
		slog.WarnContext(ctx, "model proxy: upstream returned an error", append(attrs, "upstream", h.upstream)...)
	default:
		slog.DebugContext(ctx, "model proxy: forwarded", attrs...)
	}
}

// callerKey carries the authenticated runstore.PodCaller in a request's
// context.
type callerKey struct{}

// providerErrorMax caps how much of a provider's error body is read.
const providerErrorMax = 4096

// markProviderRefusal replaces the body of a provider refusal of the key
// (401, or a 403 about authentication or permission) or of a 402 with an
// error carrying ProviderAuthMarker or ProviderCreditMarker, which Claude
// Code shows in its error and the leader classifies on (#1591). The status
// stays. The provider's own message goes to the daemon log only, with the key
// cut out. Every other response, including streams and a 403 that is not
// about the key (e.g. a moderation refusal of one request), passes through
// untouched.
func markProviderRefusal(resp *http.Response, host, apiKey string) error {
	switch resp.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusPaymentRequired:
	default:
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, providerErrorMax))
	if err != nil {
		return err
	}
	typ, msg := providerError(raw, resp.Header.Get("Content-Encoding"))
	if resp.StatusCode == http.StatusForbidden && !keyRefusal(typ, msg) {
		// Hand the body on as it came, read part first.
		resp.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(raw), resp.Body), resp.Body}
		return nil
	}
	_ = resp.Body.Close()
	marker, outType := ProviderAuthMarker, "authentication_error"
	if resp.StatusCode == http.StatusPaymentRequired {
		marker, outType = ProviderCreditMarker, "billing_error"
	}
	if apiKey != "" {
		msg = strings.ReplaceAll(msg, apiKey, "[MODEL_PROXY_API_KEY]")
	}
	pc, _ := resp.Request.Context().Value(callerKey{}).(runstore.PodCaller)
	slog.WarnContext(resp.Request.Context(), "model proxy: provider refused the key",
		"component", "modelproxy", "loop", pc.Loop, "issue", pc.Issue, "pod", pc.Pod,
		"status", resp.StatusCode, "upstream", host, "providerType", typ, "providerMessage", msg)
	body, err := json.Marshal(map[string]any{
		"type": "error",
		"error": map[string]string{
			"type":    outType,
			"message": fmt.Sprintf("%s (%s answered %d)", marker, host, resp.StatusCode),
		},
	})
	if err != nil {
		return err
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	resp.ContentLength = int64(len(body))
	resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
	resp.Header.Set("Content-Type", "application/json")
	resp.Header.Del("Content-Encoding")
	return nil
}

// moderationRE matches a 403 that refuses one request's content, not the key.
var moderationRE = regexp.MustCompile(`(?i)moderat|flagged`)

// keyRefusal reports whether a provider 403 is about the key: an
// authentication or permission error that is not a content refusal.
// Anthropic's edge answers 403 for a blocked network too; that is not the
// key either, and it carries neither type.
func keyRefusal(typ, msg string) bool {
	if typ != "authentication_error" && typ != "permission_error" {
		return false
	}
	return !moderationRE.MatchString(msg)
}

// providerError extracts the type and message of a Messages API error body,
// the message cut to one line of at most 300 characters. A gzip body is
// decoded; another encoding is named instead of logged as bytes.
func providerError(raw []byte, encoding string) (typ, msg string) {
	switch strings.ToLower(encoding) {
	case "", "identity":
	case "gzip":
		zr, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			return "", "(gzip body not readable: " + err.Error() + ")"
		}
		// A body cut at providerErrorMax ends early; use what decoded.
		raw, _ = io.ReadAll(zr)
	default:
		return "", "(body in Content-Encoding " + encoding + " not decoded)"
	}
	var e struct {
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	msg = string(raw)
	if json.Unmarshal(raw, &e) == nil && e.Error.Message != "" {
		typ, msg = e.Error.Type, e.Error.Message
	}
	msg = strings.Join(strings.Fields(msg), " ")
	if r := []rune(msg); len(r) > 300 {
		msg = string(r[:300]) + "…"
	}
	return typ, msg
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

// statusRecorder remembers the status code for the log line. ReverseProxy
// flushes through http.NewResponseController, which reaches the real writer
// via Unwrap; Unwrap is what keeps streaming working. Flush is for callers
// that type-assert http.Flusher.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	// 1xx responses are informational; the final status follows.
	if s.status == 0 && code >= 200 {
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
