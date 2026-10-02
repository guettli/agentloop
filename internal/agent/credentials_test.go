package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// clearClaudeEnvOverrides empties every variable claudeCredentialMode reads, so
// a test's reported credential mode depends only on the files it wrote. Without
// it an ANTHROPIC_API_KEY (or any sibling) that happens to be set in a
// developer's shell or a CI image would flip every mode assertion to
// "operator-env" and the failure would look like a code bug.
func clearClaudeEnvOverrides(t *testing.T) {
	t.Helper()
	for _, k := range claudeSubscriptionOAuthOverrideEnv {
		t.Setenv(k, "")
	}
}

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

// TestClaudeCredentialHealth covers the four states the run-finish telemetry
// snapshot must distinguish (issue #1179): no file at all, an unusable
// expiresAt:0 token, a past expiry and a future one.
func TestClaudeCredentialHealth(t *testing.T) {
	now := time.Now()
	future := now.Add(time.Hour).UnixMilli()
	past := now.Add(-time.Hour).UnixMilli()

	refreshFuture := now.Add(20 * 24 * time.Hour).UnixMilli()

	tests := []struct {
		name      string
		body      []byte // nil ⇒ write no file
		emptyHome bool   // true ⇒ pass "" as home
		want      ClaudeCredentialState
	}{
		{name: "no file", want: ClaudeCredentialState{Expired: true}},
		{name: "empty home", emptyHome: true, want: ClaudeCredentialState{Expired: true}},
		{
			name: "expiresAt zero",
			body: []byte(`{"claudeAiOauth":{"accessToken":"abc","expiresAt":0}}`),
			want: ClaudeCredentialState{Connected: true, Expired: true},
		},
		{
			name: "past expiry",
			body: mustJSON(t, map[string]any{
				"claudeAiOauth": map[string]any{"accessToken": "abc", "expiresAt": past},
			}),
			want: ClaudeCredentialState{Connected: true, Expired: true, ExpiresAtRaw: past},
		},
		{
			name: "future expiry",
			body: mustJSON(t, map[string]any{
				"claudeAiOauth": map[string]any{"accessToken": "abc", "expiresAt": future},
			}),
			want: ClaudeCredentialState{Connected: true, ExpiresAtRaw: future},
		},
		{
			// The ordinary state every ~8h since #1417: the accessToken has
			// lapsed but Claude Code renews it on the next run. Expired stays
			// true (it describes the accessToken) while Refreshable says no human
			// is needed — the distinction #1423 exists to make loggable.
			name: "lapsed accessToken, live refreshToken",
			body: mustJSON(t, map[string]any{
				"claudeAiOauth": map[string]any{
					"accessToken": "abc", "expiresAt": past,
					"refreshToken": "r", "refreshTokenExpiresAt": refreshFuture,
				},
			}),
			want: ClaudeCredentialState{
				Connected: true, Expired: true, ExpiresAtRaw: past,
				RefreshTokenPresent: true, RefreshTokenExpiresAtRaw: refreshFuture, Refreshable: true,
			},
		},
		{
			// The 2026-09-28 fleet hold's shape, in the variant that genuinely
			// needs a human: nothing left to renew from.
			name: "expiresAt zero with a dead refreshToken",
			body: mustJSON(t, map[string]any{
				"claudeAiOauth": map[string]any{
					"accessToken": "", "expiresAt": 0,
					"refreshToken": "r", "refreshTokenExpiresAt": past,
				},
			}),
			want: ClaudeCredentialState{
				Connected: true, Expired: true,
				RefreshTokenPresent: true, RefreshTokenExpiresAtRaw: past,
			},
		},
		{
			// Same cause string, opposite verdict: recoverable without a human.
			name: "expiresAt zero with a live refreshToken",
			body: mustJSON(t, map[string]any{
				"claudeAiOauth": map[string]any{
					"accessToken": "", "expiresAt": 0,
					"refreshToken": "r", "refreshTokenExpiresAt": refreshFuture,
				},
			}),
			want: ClaudeCredentialState{
				Connected: true, Expired: true,
				RefreshTokenPresent: true, RefreshTokenExpiresAtRaw: refreshFuture, Refreshable: true,
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clearClaudeEnvOverrides(t)
			var home string
			if !tc.emptyHome {
				home = t.TempDir()
			}
			if tc.body != nil {
				writeCredentials(t, home, tc.body)
			}
			// Every case here is a .credentials.json one, so they all report
			// OAuth mode. Set it on the expectation rather than in each table
			// row: the rows describe the credential, not the mode, and spelling
			// it out eight times would bury the one thing that varies.
			want := tc.want
			want.Mode = ClaudeCredentialModeOAuth
			if got := ClaudeCredentialHealth(home, now); got != want {
				t.Errorf("ClaudeCredentialHealth = %+v, want %+v", got, want)
			}
		})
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
