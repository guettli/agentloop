package otlpauth

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The whole point of the file-per-request round tripper is that a rotated
// token file is picked up without restarting the process. Without this test
// the class of bug the package exists to prevent — "read once, serve stale
// for an hour" — can silently return, so keep it in the test suite.
func TestTokenRoundTripperReReadsFileEveryRequest(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "token")
	writeToken(t, path, "first-token")

	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	client := &http.Client{Transport: &tokenRoundTripper{path: path}}

	do(t, client, srv.URL)

	// Rotate the projected token file between calls; the second request must
	// carry the new token or the kubelet's hourly rotation silently breaks
	// export in production.
	writeToken(t, path, "rotated-token")

	do(t, client, srv.URL)

	if len(seen) != 2 {
		t.Fatalf("server saw %d requests, want 2", len(seen))
	}
	if seen[0] != "Bearer first-token" {
		t.Errorf("first request presented %q, want %q", seen[0], "Bearer first-token")
	}
	if seen[1] != "Bearer rotated-token" {
		t.Errorf("second request presented %q, want %q — file rotation was not honoured", seen[1], "Bearer rotated-token")
	}
}

// A missing or unreadable token file must fail loudly, not send an
// unauthenticated request the gateway silently drops.
func TestTokenRoundTripperFailsLoudlyOnMissingFile(t *testing.T) {
	sent := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent = true
	}))
	t.Cleanup(srv.Close)

	client := &http.Client{Transport: &tokenRoundTripper{path: filepath.Join(t.TempDir(), "does-not-exist")}}

	req, err := http.NewRequest(http.MethodPost, srv.URL, strings.NewReader("payload"))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err == nil {
		t.Fatal("expected an error when the token file is missing, got nil")
	}
	if resp != nil {
		_ = resp.Body.Close()
	}
	if sent {
		t.Fatal("an unauthenticated request reached the server when the token was unreadable")
	}
}

// A trailing newline in the projected file is common (echoing into a file
// leaves one). The gateway would reject "Bearer eyJ...\n" — trim it.
func TestReadTokenTrimsTrailingWhitespace(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "token")
	if err := os.WriteFile(path, []byte("abc\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := readToken(path)
	if err != nil {
		t.Fatal(err)
	}
	if got != "abc" {
		t.Errorf("readToken = %q, want %q", got, "abc")
	}
}

// An empty file is treated as an error: a zero-length bearer would be a
// silently-dropped unauthenticated request.
func TestReadTokenRejectsEmptyFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "token")
	if err := os.WriteFile(path, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readToken(path); err == nil {
		t.Fatal("expected error for empty token file, got nil")
	}
}

// HTTPClient() returns (nil, nil) when the env var is unset, so the exporter
// falls through to today's OTEL_EXPORTER_OTLP_HEADERS-based auth unchanged.
// Do NOT let this test set AGENTLOOP_OTLP_TOKEN_FILE on other tests.
func TestHTTPClientOffWhenEnvUnset(t *testing.T) {
	t.Setenv(TokenFileEnv, "")
	c, err := HTTPClient()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if c != nil {
		t.Errorf("HTTPClient returned a non-nil client with %s unset; the static-header path would be shadowed", TokenFileEnv)
	}
}

// When the env var is set, HTTPClient returns a client that stamps the token
// from the named file onto every request.
func TestHTTPClientOnWhenEnvSet(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "token")
	writeToken(t, path, "hello-token")
	t.Setenv(TokenFileEnv, path)

	var seen string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.Header.Get("Authorization")
	}))
	t.Cleanup(srv.Close)

	c, err := HTTPClient()
	if err != nil {
		t.Fatalf("HTTPClient: %v", err)
	}
	if c == nil {
		t.Fatal("HTTPClient returned nil with the env var set")
	}
	do(t, c, srv.URL)
	if seen != "Bearer hello-token" {
		t.Errorf("server saw Authorization=%q, want %q", seen, "Bearer hello-token")
	}
}

// HTTPClient at wiring time surfaces a missing-file error to the caller, so an
// operator sees the misconfiguration in the logs instead of a quietly-broken
// exporter.
func TestHTTPClientFailsWhenTokenFileMissing(t *testing.T) {
	t.Setenv(TokenFileEnv, filepath.Join(t.TempDir(), "does-not-exist"))
	c, err := HTTPClient()
	if err == nil {
		t.Fatal("expected an error when the token file is missing, got nil")
	}
	if c != nil {
		t.Error("HTTPClient returned a non-nil client alongside the error")
	}
	// The error message must not smuggle the token itself out — it never
	// existed here, but the shape of the error (fs error, path) is what a
	// future refactor could accidentally start including the file contents
	// in. Guard against it.
	if strings.Contains(err.Error(), "Bearer") {
		t.Errorf("error message unexpectedly mentions Bearer scheme: %v", err)
	}
}

// The error path from RoundTrip must never leak the token itself. A token in
// an error string would show up in stderr — internal/logging redacts messages
// but not everything (a panic, a returned error from HTTP transport) passes
// through it.
func TestRoundTripErrorDoesNotLeakToken(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "token")
	writeToken(t, path, "super-secret-token")

	rt := &tokenRoundTripper{base: brokenTransport{}, path: path}
	req, err := http.NewRequest(http.MethodPost, "http://example.invalid/", strings.NewReader(""))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := rt.RoundTrip(req)
	if err == nil {
		t.Fatal("expected transport error, got nil")
	}
	if resp != nil {
		_ = resp.Body.Close()
	}
	if strings.Contains(err.Error(), "super-secret-token") {
		t.Errorf("token leaked into transport error: %v", err)
	}
}

type brokenTransport struct{}

func (brokenTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errBroken
}

var errBroken = errors.New("dial: refused")

func writeToken(t *testing.T, path, token string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(token), 0o600); err != nil {
		t.Fatal(err)
	}
}

func do(t *testing.T, c *http.Client, url string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader("payload"))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
}
