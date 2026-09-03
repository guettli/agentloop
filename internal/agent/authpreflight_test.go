package agent

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writeValidClaudeCredentials writes an unexpired .credentials.json into home
// so claudeAuthPreflight is a no-op — used by Run() tests that exercise the
// downstream acpx path and must clear the auth preflight first (issue #746).
func writeValidClaudeCredentials(t *testing.T, home string) {
	t.Helper()
	writeCredentials(t, home, mustJSON(t, map[string]any{
		"claudeAiOauth": map[string]any{
			"accessToken": "test-token",
			"expiresAt":   time.Now().Add(time.Hour).UnixMilli(),
		},
	}))
}

// TestClaudeAuthPreflightValid: a usable (unexpired) token passes the guard.
func TestClaudeAuthPreflightValid(t *testing.T) {
	home := t.TempDir()
	future := time.Now().Add(time.Hour).UnixMilli()
	writeCredentials(t, home, mustJSON(t, map[string]any{
		"claudeAiOauth": map[string]any{"accessToken": "abc", "expiresAt": future},
	}))
	if err := claudeAuthPreflight(home, time.Now()); err != nil {
		t.Fatalf("valid credentials rejected: %v", err)
	}
}

// TestClaudeAuthPreflightNoHome: an unset HOME is a fast, self-describing error
// rather than a nil "looks fine" — a worker with no HOME cannot authenticate.
func TestClaudeAuthPreflightNoHome(t *testing.T) {
	err := claudeAuthPreflight("", time.Now())
	if err == nil {
		t.Fatal("empty HOME should fail the preflight")
	}
	if !strings.Contains(err.Error(), "HOME is not set") {
		t.Errorf("message should name the missing HOME, got: %v", err)
	}
}

// TestClaudeAuthPreflightMissing: no credentials file → fail, and the message
// names the missing-token state and the credentials path.
func TestClaudeAuthPreflightMissing(t *testing.T) {
	home := t.TempDir() // no .claude/.credentials.json written
	err := claudeAuthPreflight(home, time.Now())
	if err == nil {
		t.Fatal("missing credentials should fail the preflight")
	}
	if !strings.Contains(err.Error(), "no readable claudeAiOauth token") {
		t.Errorf("message should name the missing-token state, got: %v", err)
	}
	if !strings.Contains(err.Error(), filepath.Join(home, ".claude", ".credentials.json")) {
		t.Errorf("message should name the credentials path, got: %v", err)
	}
}

// TestClaudeAuthPreflightZeroExpiry reproduces the 2026-09-03 outage state
// (accessToken="", expiresAt:0 — a failed silent refresh) and asserts the
// preflight fails with a message that names that specific state.
func TestClaudeAuthPreflightZeroExpiry(t *testing.T) {
	home := t.TempDir()
	writeCredentials(t, home, []byte(`{"claudeAiOauth":{"accessToken":"","refreshToken":"","expiresAt":0,"subscriptionType":"max"}}`))
	err := claudeAuthPreflight(home, time.Now())
	if err == nil {
		t.Fatal("zero-expiry credentials should fail the preflight")
	}
	if !strings.Contains(err.Error(), "expiresAt<=0") {
		t.Errorf("message should name the zero-expiry state, got: %v", err)
	}
}

// TestClaudeAuthPreflightExpired: a past expiry fails and the message quotes
// the expiry timestamp so the operator can see how stale the token is.
func TestClaudeAuthPreflightExpired(t *testing.T) {
	home := t.TempDir()
	past := time.Now().Add(-2 * time.Hour)
	writeCredentials(t, home, mustJSON(t, map[string]any{
		"claudeAiOauth": map[string]any{"accessToken": "abc", "expiresAt": past.UnixMilli()},
	}))
	err := claudeAuthPreflight(home, time.Now())
	if err == nil {
		t.Fatal("expired credentials should fail the preflight")
	}
	if !strings.Contains(err.Error(), "expired at") {
		t.Errorf("message should name the expired state, got: %v", err)
	}
}

// TestClaudeAuthPreflightErrorKindRoutesToAuthHold locks in the contract that
// makes the fix work: the staged preflight failure must carry the errorKind
// the leader routes on (IsAuthError → handleAuthHold), so a dead token arms
// the auth hold and prompts a reconnect instead of a generic timeout.
func TestClaudeAuthPreflightErrorKindRoutesToAuthHold(t *testing.T) {
	if claudeAuthPreflightErrorKind != "authentication_failed" {
		t.Fatalf("preflight errorKind must be acpx's authentication_failed, got %q", claudeAuthPreflightErrorKind)
	}
	if !IsAuthError(Result{ErrorKind: claudeAuthPreflightErrorKind}) {
		t.Error("a result carrying the preflight errorKind must be classified as an auth error")
	}
}

// TestWriteClaudeAuthPreflightFailureStagesAuthResult asserts the end-to-end
// staging: writeClaudeAuthPreflightFailure writes an output.json that
// ParseResult reads back as a failed, auth-classified result quoting the cause.
func TestWriteClaudeAuthPreflightFailureStagesAuthResult(t *testing.T) {
	runDir := t.TempDir()
	outputPath := filepath.Join(runDir, "output.json")
	stderrPath := filepath.Join(runDir, "stderr")

	cause := claudeAuthPreflight(t.TempDir(), time.Now()) // a real "missing token" error
	if cause == nil {
		t.Fatal("expected a preflight error to stage")
	}
	if err := writeClaudeAuthPreflightFailure(outputPath, stderrPath, cause); err != nil {
		t.Fatalf("staging preflight failure: %v", err)
	}

	res, err := ReadResult(runDir)
	if err != nil {
		t.Fatalf("reading staged result: %v", err)
	}
	if res.Success {
		t.Error("staged preflight failure must not be a success")
	}
	if !IsAuthError(res) {
		t.Errorf("staged result must classify as an auth error, got errorKind=%q msg=%q", res.ErrorKind, res.ErrorMessage)
	}
	if !strings.Contains(res.ErrorMessage, "issue #746") {
		t.Errorf("staged message should carry the cause, got: %q", res.ErrorMessage)
	}
}

// TestWriteClaudeAuthPreflightFailureNoop: a nil cause or empty output path is
// a no-op, matching writeStartupPreflightFailure's contract.
func TestWriteClaudeAuthPreflightFailureNoop(t *testing.T) {
	if err := writeClaudeAuthPreflightFailure("", "", nil); err != nil {
		t.Errorf("empty inputs should be a no-op, got: %v", err)
	}
	if err := writeClaudeAuthPreflightFailure(filepath.Join(t.TempDir(), "output.json"), "", nil); err != nil {
		t.Errorf("nil cause should be a no-op, got: %v", err)
	}
}
