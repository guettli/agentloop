package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeCredentials(t *testing.T, home string, body []byte) {
	t.Helper()
	dir := filepath.Join(home, ".claude")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".credentials.json"), body, 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestAuthCredentialsValidMissingHome covers the "no HOME" case: the loop
// treats it as "no credentials on disk", not as an error.
func TestAuthCredentialsValidMissingHome(t *testing.T) {
	if AuthCredentialsValid("", time.Now()) {
		t.Error("empty home should return false")
	}
	if AuthCredentialsValid(filepath.Join(t.TempDir(), "nope"), time.Now()) {
		t.Error("non-existent home should return false")
	}
}

// TestAuthCredentialsValidUnexpired covers the happy path: a
// .credentials.json with an expiresAt strictly after now yields true.
func TestAuthCredentialsValidUnexpired(t *testing.T) {
	home := t.TempDir()
	future := time.Now().Add(1 * time.Hour).UnixMilli()
	body := mustJSON(t, map[string]any{
		"claudeAiOauth": map[string]any{"accessToken": "abc", "expiresAt": future},
	})
	writeCredentials(t, home, body)

	if !AuthCredentialsValid(home, time.Now()) {
		t.Error("unexpired credentials rejected")
	}
}

// TestAuthCredentialsValidExpired covers the operator-must-refresh case:
// an expiresAt at or before now yields false so an auth hold stays put.
func TestAuthCredentialsValidExpired(t *testing.T) {
	home := t.TempDir()
	past := time.Now().Add(-1 * time.Hour).UnixMilli()
	body := mustJSON(t, map[string]any{
		"claudeAiOauth": map[string]any{"accessToken": "abc", "expiresAt": past},
	})
	writeCredentials(t, home, body)

	if AuthCredentialsValid(home, time.Now()) {
		t.Error("expired credentials accepted")
	}
}

// TestAuthCredentialsValidMalformed covers the "corrupt file" case: a
// non-JSON body must be reported as "not valid", not crash the loop.
func TestAuthCredentialsValidMalformed(t *testing.T) {
	home := t.TempDir()
	writeCredentials(t, home, []byte("not json"))
	if AuthCredentialsValid(home, time.Now()) {
		t.Error("malformed credentials accepted")
	}
}

// TestAuthCredentialsValidMissingExpiresAt covers a credentials file whose
// oauth block has no expiresAt at all — the loop treats an unset / zero
// expiry as "no known expiry, do not trust", not "never expires".
func TestAuthCredentialsValidMissingExpiresAt(t *testing.T) {
	home := t.TempDir()
	writeCredentials(t, home, []byte(`{"claudeAiOauth":{"accessToken":"abc"}}`))
	if AuthCredentialsValid(home, time.Now()) {
		t.Error("credentials without expiresAt should be rejected")
	}
}

// TestCredentialsFingerprintDeterministic covers the fingerprint contract:
// the digest is stable for the same token, changes when the token changes
// and is empty when there is no token on disk.
func TestCredentialsFingerprintDeterministic(t *testing.T) {
	homeA := t.TempDir()
	writeCredentials(t, homeA, mustJSON(t, map[string]any{
		"claudeAiOauth": map[string]any{"accessToken": "same-token", "expiresAt": time.Now().Add(time.Hour).UnixMilli()},
	}))
	homeB := t.TempDir()
	writeCredentials(t, homeB, mustJSON(t, map[string]any{
		"claudeAiOauth": map[string]any{"accessToken": "same-token", "expiresAt": time.Now().Add(time.Hour).UnixMilli()},
	}))
	homeC := t.TempDir()
	writeCredentials(t, homeC, mustJSON(t, map[string]any{
		"claudeAiOauth": map[string]any{"accessToken": "different-token", "expiresAt": time.Now().Add(time.Hour).UnixMilli()},
	}))

	fpA := CredentialsFingerprint(homeA)
	fpB := CredentialsFingerprint(homeB)
	fpC := CredentialsFingerprint(homeC)
	if fpA == "" || fpB == "" {
		t.Fatalf("fingerprint should be non-empty for a real token, got %q / %q", fpA, fpB)
	}
	if fpA != fpB {
		t.Errorf("same token yielded different fingerprints: %q vs %q", fpA, fpB)
	}
	if fpA == fpC {
		t.Errorf("different tokens produced the same fingerprint")
	}
	if CredentialsFingerprint(t.TempDir()) != "" {
		t.Error("missing credentials should fingerprint as empty")
	}
	if CredentialsFingerprint("") != "" {
		t.Error("empty home should fingerprint as empty")
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
