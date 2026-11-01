package tracker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// stubRT returns a fixed response/error for every request.
type stubRT struct {
	status int
	err    error
}

func (s stubRT) RoundTrip(req *http.Request) (*http.Response, error) {
	if s.err != nil {
		return nil, s.err
	}
	return &http.Response{
		StatusCode: s.status,
		Body:       io.NopCloser(strings.NewReader("")),
		Request:    req,
		Header:     make(http.Header),
	}, nil
}

// captureLogs swaps the default logger for one writing JSON records to buf for
// the duration of the test.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

func TestErrorLogTransportLogsByStatus(t *testing.T) {
	cases := []struct {
		name      string
		status    int
		err       error
		wantLevel string // "" = no log expected
	}{
		{"2xx is silent", http.StatusOK, nil, ""},
		{"304 is silent", http.StatusNotModified, nil, ""},
		{"403 is silent (expected control flow)", http.StatusForbidden, nil, ""},
		{"404 is silent (expected control flow)", http.StatusNotFound, nil, ""},
		{"422 warns", http.StatusUnprocessableEntity, nil, "WARN"},
		{"5xx errors", http.StatusInternalServerError, nil, "ERROR"},
		{"transport error errors", 0, errors.New("dial tcp: boom"), "ERROR"},
		{"context canceled is silent", 0, context.Canceled, ""},
		{"deadline exceeded is silent", 0, context.DeadlineExceeded, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			buf := captureLogs(t)
			rt := errorLogTransport{next: stubRT{status: tc.status, err: tc.err}}

			req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet,
				"https://api.github.com/repos/o/r/pulls/7", nil)
			resp, err := rt.RoundTrip(req)
			if resp != nil && resp.Body != nil {
				defer func() { _ = resp.Body.Close() }()
			}

			// Pass-through: the wrapped transport's result is returned verbatim.
			if tc.err != nil {
				if !errors.Is(err, tc.err) {
					t.Fatalf("err = %v, want %v", err, tc.err)
				}
			} else {
				if err != nil {
					t.Fatalf("unexpected err: %v", err)
				}
				if resp == nil || resp.StatusCode != tc.status {
					t.Fatalf("resp status = %v, want %d", resp, tc.status)
				}
			}

			out := strings.TrimSpace(buf.String())
			if tc.wantLevel == "" {
				if out != "" {
					t.Fatalf("expected no log, got: %s", out)
				}
				return
			}
			if out == "" {
				t.Fatalf("expected a %s log, got none", tc.wantLevel)
			}
			var rec map[string]any
			if err := json.Unmarshal([]byte(out), &rec); err != nil {
				t.Fatalf("log is not one JSON record (%v): %s", err, out)
			}
			if rec["level"] != tc.wantLevel {
				t.Fatalf("level = %v, want %s", rec["level"], tc.wantLevel)
			}
			// The route is normalized (no PR number), so it stays low-cardinality
			// and matches the error span's name.
			if got := rec["route"]; got != "/repos/{owner}/{repo}/pulls/{n}" {
				t.Fatalf("route = %v, want normalized route", got)
			}
			if rec["method"] != http.MethodGet {
				t.Fatalf("method = %v, want GET", rec["method"])
			}
			if rec["component"] != "tracker" {
				t.Fatalf("component = %v, want tracker", rec["component"])
			}
		})
	}
}

// TestErrorLogTransportNamesCredential: a 401 line says which token was
// rejected, and a Client that doesn't know leaves the attribute out.
func TestErrorLogTransportNamesCredential(t *testing.T) {
	for _, credential := range []string{"personal github.com token of alice", ""} {
		buf := captureLogs(t)
		rt := errorLogTransport{next: stubRT{status: http.StatusUnauthorized}, credential: credential}
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost,
			"https://api.github.com/repos/o/r/issues/7/comments", nil)
		resp, err := rt.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		var rec map[string]any
		if err := json.Unmarshal(buf.Bytes(), &rec); err != nil {
			t.Fatalf("log is not one JSON record (%v): %s", err, buf.String())
		}
		got, ok := rec["credential"]
		if credential == "" {
			if ok {
				t.Errorf("credential = %v, want absent", got)
			}
			continue
		}
		if got != credential {
			t.Errorf("credential = %v, want %q", got, credential)
		}
	}
}

// TestErrorLogTransportNilNext falls back to http.DefaultTransport rather than
// panicking on a zero-value transport.
func TestErrorLogTransportNilNext(t *testing.T) {
	captureLogs(t)
	rt := errorLogTransport{}
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://127.0.0.1:0/", nil)
	// The dial fails; we only assert it does not panic and surfaces an error.
	resp, err := rt.RoundTrip(req)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err == nil {
		t.Fatal("expected a transport error against an unreachable host")
	}
}

// ctxCaptureHandler records the context each record is emitted with.
type ctxCaptureHandler struct{ got func(context.Context) }

func (h *ctxCaptureHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *ctxCaptureHandler) Handle(ctx context.Context, _ slog.Record) error {
	h.got(ctx)
	return nil
}
func (h *ctxCaptureHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *ctxCaptureHandler) WithGroup(string) slog.Handler      { return h }

// TestErrorLogTransportUsesRequestContext is the crux of the whole change: the
// log must be emitted with the request's own context. That context is what
// carries otelhttp's client span, and only if it reaches the slog call does
// otelslog stamp the span's trace_id/span_id onto the record so the log
// correlates to the exact error span. (The stamping itself is the logging
// package's job and is tested there; here we prove the context is threaded
// through rather than dropped.)
func TestErrorLogTransportUsesRequestContext(t *testing.T) {
	type marker struct{}
	var gotCtx context.Context
	prev := slog.Default()
	slog.SetDefault(slog.New(&ctxCaptureHandler{got: func(ctx context.Context) { gotCtx = ctx }}))
	t.Cleanup(func() { slog.SetDefault(prev) })

	rt := errorLogTransport{next: stubRT{status: http.StatusInternalServerError}}
	ctx := context.WithValue(context.Background(), marker{}, "present")
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.github.com/repos/o/r", nil)
	resp, _ := rt.RoundTrip(req)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}

	if gotCtx == nil {
		t.Fatal("no log was emitted for a 5xx response")
	}
	if gotCtx.Value(marker{}) != "present" {
		t.Fatal("log was emitted with a different context; span correlation would be lost")
	}
}

// TestErrorLogTransportFlagsUnauthorized: only a 401 sets the rejected flag
// CachedClient consults to re-run the write-access preflight.
func TestErrorLogTransportFlagsUnauthorized(t *testing.T) {
	captureLogs(t)
	for _, tc := range []struct {
		status int
		want   bool
	}{
		{http.StatusOK, false},
		{http.StatusForbidden, false},
		{http.StatusNotFound, false},
		{http.StatusInternalServerError, false},
		{http.StatusUnauthorized, true},
	} {
		var rejected atomic.Bool
		rt := errorLogTransport{next: stubRT{status: tc.status}, rejected: &rejected}
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet,
			"https://api.github.com/repos/o/r/pulls", nil)
		resp, err := rt.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if got := rejected.Load(); got != tc.want {
			t.Errorf("status %d: rejected = %v, want %v", tc.status, got, tc.want)
		}
	}
}

// TestInstrumentedHTTPClientFlagsUnauthorized: the rejected flag passed to
// instrumentedHTTPClient is the one its transport stack sets on a 401, so the
// wiring newWithToken relies on can't silently drop it.
func TestInstrumentedHTTPClientFlagsUnauthorized(t *testing.T) {
	captureLogs(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	rejected := new(atomic.Bool)
	hc := instrumentedHTTPClient(nil, "loop", "o/r", "", rejected)
	cli := &Client{httpClient: hc, authRejected: rejected}
	resp, err := hc.Get(srv.URL + "/repos/o/r/pulls")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if !cli.TakeAuthRejected() {
		t.Fatal("a 401 through the instrumented client must set the rejected flag")
	}
	if cli.TakeAuthRejected() {
		t.Fatal("TakeAuthRejected must clear the flag")
	}
}
