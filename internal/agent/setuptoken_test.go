package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writeSetupToken stores a setup-token record for a test and returns it.
func writeSetupToken(t *testing.T, home string, tok ClaudeSetupToken) ClaudeSetupToken {
	t.Helper()
	if err := WriteClaudeSetupToken(home, tok); err != nil {
		t.Fatalf("WriteClaudeSetupToken: %v", err)
	}
	return tok
}

// TestClaudeSetupTokenRoundTrip covers the store for all three expiry sources.
// The source is persisted data, not a derived flag, because the UI has to be
// able to say WHY a date is trustworthy — so it must survive a round trip
// verbatim.
func TestClaudeSetupTokenRoundTrip(t *testing.T) {
	now := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
	operatorExpiry := now.Add(300 * 24 * time.Hour)

	tests := []struct {
		name       string
		expiresAt  time.Time
		source     string
		wantExpiry time.Time
		wantSource string
	}{
		{
			name:       "cli expiry is stored verbatim",
			expiresAt:  operatorExpiry,
			source:     ClaudeSetupTokenSourceCLI,
			wantExpiry: operatorExpiry,
			wantSource: ClaudeSetupTokenSourceCLI,
		},
		{
			name:       "operator expiry is stored verbatim",
			expiresAt:  operatorExpiry,
			source:     ClaudeSetupTokenSourceOperator,
			wantExpiry: operatorExpiry,
			wantSource: ClaudeSetupTokenSourceOperator,
		},
		{
			name:       "no expiry falls through to the labelled estimate",
			expiresAt:  time.Time{},
			source:     ClaudeSetupTokenSourceOperator,
			wantExpiry: now.Add(claudeSetupTokenLifetime),
			wantSource: ClaudeSetupTokenSourceEstimated,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			rec, err := NewClaudeSetupToken("sk-ant-oat01-abc", now, tc.expiresAt, tc.source)
			if err != nil {
				t.Fatalf("NewClaudeSetupToken: %v", err)
			}
			writeSetupToken(t, home, rec)

			got, ok := ReadClaudeSetupToken(home)
			if !ok {
				t.Fatal("ReadClaudeSetupToken: want ok")
			}
			if got.Token != "sk-ant-oat01-abc" {
				t.Errorf("Token = %q", got.Token)
			}
			if !got.MintedAt.Equal(now) {
				t.Errorf("MintedAt = %v, want %v", got.MintedAt, now)
			}
			if !got.ExpiresAt.Equal(tc.wantExpiry) {
				t.Errorf("ExpiresAt = %v, want %v", got.ExpiresAt, tc.wantExpiry)
			}
			if got.ExpiresAtSource != tc.wantSource {
				t.Errorf("ExpiresAtSource = %q, want %q", got.ExpiresAtSource, tc.wantSource)
			}
		})
	}
}

// TestClaudeSetupTokenFileMode pins the 0600 mode. The file holds a credential
// worth a year, and the credential archive copies it to every worker, so a
// world-readable mode would widen its reach well past the daemon.
func TestClaudeSetupTokenFileMode(t *testing.T) {
	home := t.TempDir()
	writeSetupToken(t, home, ClaudeSetupToken{Token: "sk-ant-oat01-abc", MintedAt: time.Now()})
	info, err := os.Stat(filepath.Join(home, ".claude", ".agentloop-setup-token.json"))
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("mode = %v, want 0600", perm)
	}
}

// TestClaudeSetupTokenInsideClaudeDir pins the location. The whole point of
// storing it under $HOME/.claude is that runstore.CredentialEntries already
// packs that directory, so the token reaches a PV-free worker over the one
// credential path Claude auth already uses. Moving it out silently breaks
// worker delivery with no other test failing.
func TestClaudeSetupTokenInsideClaudeDir(t *testing.T) {
	home := t.TempDir()
	got := claudeSetupTokenPath(home)
	want := filepath.Join(home, ".claude", ".agentloop-setup-token.json")
	if got != want {
		t.Errorf("claudeSetupTokenPath = %q, want %q", got, want)
	}
}

// TestReadClaudeSetupTokenRejects covers every state that is NOT a credential.
// No silent fallbacks: a record we cannot read must report ok=false, because
// every mode-aware predicate keys on that answer and reporting a token that
// does not exist would make them all describe a credential nobody has.
func TestReadClaudeSetupTokenRejects(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{"malformed json", `{"token":`},
		{"empty token", `{"token":"","mintedAt":"2026-10-02T12:00:00Z"}`},
		{"whitespace token", `{"token":"   ","mintedAt":"2026-10-02T12:00:00Z"}`},
		{"empty object", `{}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			dir := filepath.Join(home, ".claude")
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, ".agentloop-setup-token.json"), []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, ok := ReadClaudeSetupToken(home); ok {
				t.Error("want ok=false")
			}
		})
	}

	if _, ok := ReadClaudeSetupToken(""); ok {
		t.Error("empty home: want ok=false")
	}
	if _, ok := ReadClaudeSetupToken(t.TempDir()); ok {
		t.Error("absent file: want ok=false")
	}
}

// TestReadClaudeSetupTokenUnknownSourceIsEstimated covers the one place a
// degraded record is accepted rather than rejected: an unknown or missing
// expiresAtSource still authenticates the fleet, it is only the DATE's
// provenance that degrades — and "estimated" is the honest label for a date of
// unknown provenance.
func TestReadClaudeSetupTokenUnknownSourceIsEstimated(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, ".claude")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	body := `{"token":"sk-ant-oat01-abc","mintedAt":"2026-10-02T12:00:00Z","expiresAt":"2027-10-02T12:00:00Z","expiresAtSource":"from-the-future"}`
	if err := os.WriteFile(filepath.Join(dir, ".agentloop-setup-token.json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	tok, ok := ReadClaudeSetupToken(home)
	if !ok {
		t.Fatal("want ok=true: an unknown source must not void the credential")
	}
	if tok.ExpiresAtSource != ClaudeSetupTokenSourceEstimated {
		t.Errorf("ExpiresAtSource = %q, want %q", tok.ExpiresAtSource, ClaudeSetupTokenSourceEstimated)
	}
	if !tok.ExpiresAt.Equal(time.Date(2027, 10, 2, 12, 0, 0, 0, time.UTC)) {
		t.Errorf("ExpiresAt = %v, want the stored date kept", tok.ExpiresAt)
	}
}

// TestNewClaudeSetupTokenRejects covers the explicit-failure rule: an unknown
// expiry source is an error, not a silent downgrade to "estimated". The label
// is the whole point of the field, so a wrong one would make the UI lie.
func TestNewClaudeSetupTokenRejects(t *testing.T) {
	now := time.Now()
	if _, err := NewClaudeSetupToken("  ", now, time.Time{}, ClaudeSetupTokenSourceOperator); err == nil {
		t.Error("empty token: want an error")
	}
	if _, err := NewClaudeSetupToken("sk-ant-oat01-abc", now, now.Add(time.Hour), "guessed"); err == nil {
		t.Error("unknown source with a real expiry: want an error")
	}
	// "estimated" is only ever derived, never passed in: a caller handing it an
	// explicit date and calling it an estimate is a contradiction.
	if _, err := NewClaudeSetupToken("sk-ant-oat01-abc", now, now.Add(time.Hour), ClaudeSetupTokenSourceEstimated); err == nil {
		t.Error("explicit date labelled estimated: want an error")
	}
}

// TestRemoveClaudeSetupTokenRevertsToOAuth covers the escape hatch: removing
// the token puts the fleet back on .credentials.json, which is what makes
// setup-token mode safe to try.
func TestRemoveClaudeSetupTokenRevertsToOAuth(t *testing.T) {
	clearClaudeEnvOverrides(t)
	home := t.TempDir()
	writeSetupToken(t, home, ClaudeSetupToken{Token: "sk-ant-oat01-abc", MintedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour)})
	if claudeCredentialMode(home) != ClaudeCredentialModeSetupToken {
		t.Fatal("precondition: want setup-token mode")
	}
	if err := RemoveClaudeSetupToken(home); err != nil {
		t.Fatalf("RemoveClaudeSetupToken: %v", err)
	}
	if claudeCredentialMode(home) != ClaudeCredentialModeOAuth {
		t.Error("after removal: want oauth mode")
	}
	// Idempotent: removing an absent token is success, so a double-click in the
	// UI is not an error.
	if err := RemoveClaudeSetupToken(home); err != nil {
		t.Errorf("second RemoveClaudeSetupToken: %v", err)
	}
}

// TestClaudeCredentialMode covers all three states, including the one the
// distinction exists for: an operator-supplied environment credential must NOT
// be reported as an agentloop-managed setup-token, because agentloop knows
// nothing about its expiry and must claim nothing.
func TestClaudeCredentialMode(t *testing.T) {
	now := time.Now()
	tests := []struct {
		name     string
		env      map[string]string
		token    bool
		creds    bool
		wantMode string
	}{
		{"no credential at all", nil, false, false, ClaudeCredentialModeOAuth},
		{"credentials file only", nil, false, true, ClaudeCredentialModeOAuth},
		{"managed setup-token", nil, true, false, ClaudeCredentialModeSetupToken},
		{"managed setup-token alongside a session file", nil, true, true, ClaudeCredentialModeSetupToken},
		{
			name:     "operator-supplied oauth token outranks both files",
			env:      map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "sk-ant-oat01-operator"},
			token:    true,
			creds:    true,
			wantMode: ClaudeCredentialModeOperatorEnv,
		},
		{
			name:     "operator-supplied api key",
			env:      map[string]string{"ANTHROPIC_API_KEY": "sk-ant-api-operator"},
			wantMode: ClaudeCredentialModeOperatorEnv,
		},
		{
			name:     "operator-supplied base url",
			env:      map[string]string{"ANTHROPIC_BASE_URL": "https://openrouter.ai/api"},
			wantMode: ClaudeCredentialModeOperatorEnv,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clearClaudeEnvOverrides(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			home := t.TempDir()
			if tc.token {
				writeSetupToken(t, home, ClaudeSetupToken{Token: "sk-ant-oat01-managed", MintedAt: now, ExpiresAt: now.Add(time.Hour)})
			}
			if tc.creds {
				writeCredentials(t, home, mustJSON(t, map[string]any{
					"claudeAiOauth": map[string]any{"accessToken": "abc", "expiresAt": now.Add(time.Hour).UnixMilli()},
				}))
			}
			if got := claudeCredentialMode(home); got != tc.wantMode {
				t.Errorf("claudeCredentialMode = %q, want %q", got, tc.wantMode)
			}
			if got := ClaudeCredentialHealth(home, now).Mode; got != tc.wantMode {
				t.Errorf("ClaudeCredentialHealth.Mode = %q, want %q", got, tc.wantMode)
			}
		})
	}
}

// TestClaudeCredentialHealthSetupToken covers the telemetry view in setup-token
// mode: it must describe the token, not a session file sitting unused behind it.
// Reporting the file's health here is how the fleet's logs would claim a healthy
// credential while every run failed on the token (or the reverse).
func TestClaudeCredentialHealthSetupToken(t *testing.T) {
	clearClaudeEnvOverrides(t)
	now := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
	live := now.Add(200 * 24 * time.Hour)

	home := t.TempDir()
	writeSetupToken(t, home, ClaudeSetupToken{
		Token: "sk-ant-oat01-abc", MintedAt: now.Add(-24 * time.Hour),
		ExpiresAt: live, ExpiresAtSource: ClaudeSetupTokenSourceOperator,
	})
	// A perfectly healthy session file, which must not influence anything.
	writeCredentials(t, home, mustJSON(t, map[string]any{
		"claudeAiOauth": map[string]any{
			"accessToken": "session", "expiresAt": now.Add(8 * time.Hour).UnixMilli(),
			"refreshToken": "r", "refreshTokenExpiresAt": now.Add(24 * 24 * time.Hour).UnixMilli(),
		},
	}))

	got := ClaudeCredentialHealth(home, now)
	want := ClaudeCredentialState{
		Connected:                 true,
		Expired:                   false,
		ExpiresAtRaw:              live.UnixMilli(),
		Mode:                      ClaudeCredentialModeSetupToken,
		SetupTokenExpiresAtSource: ClaudeSetupTokenSourceOperator,
	}
	if got != want {
		t.Errorf("ClaudeCredentialHealth = %+v, want %+v", got, want)
	}

	// Past its expiry the token reports expired and still not refreshable:
	// nothing renews a setup-token, so there is no self-healing state to claim.
	past := ClaudeCredentialHealth(home, live.Add(time.Second))
	if !past.Expired {
		t.Error("past the expiry: want Expired")
	}
	if past.Refreshable || past.RefreshTokenPresent {
		t.Error("a setup-token has no refresh half; want both false")
	}
}

// TestSetupTokenModeAwarePredicates covers the four .credentials.json-only
// predicates the loop and the Web UI branch on. If they kept reading the
// session file in setup-token mode the UI would report the wrong credential and
// an auth hold could never release on a rotation.
func TestSetupTokenModeAwarePredicates(t *testing.T) {
	now := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
	home := t.TempDir()
	// An EXPIRED, unrefreshable session file: in OAuth mode this is the "a
	// human must reconnect" state, so if the predicates ignored the mode the
	// fleet would stay parked with a perfectly live setup-token on disk.
	writeCredentials(t, home, mustJSON(t, map[string]any{
		"claudeAiOauth": map[string]any{"accessToken": "dead", "expiresAt": now.Add(-time.Hour).UnixMilli()},
	}))
	if AuthCredentialsValid(home, now) || AuthCredentialsRefreshable(home, now) {
		t.Fatal("precondition: the session file must be dead")
	}

	writeSetupToken(t, home, ClaudeSetupToken{
		Token: "sk-ant-oat01-first", MintedAt: now, ExpiresAt: now.Add(365 * 24 * time.Hour),
		ExpiresAtSource: ClaudeSetupTokenSourceOperator,
	})

	if !AuthCredentialsValid(home, now) {
		t.Error("AuthCredentialsValid: a live setup-token must read as valid")
	}
	if AuthCredentialsRefreshable(home, now) {
		t.Error("AuthCredentialsRefreshable: nothing renews a setup-token")
	}

	fp := CredentialsFingerprint(home)
	if fp == "" {
		t.Fatal("CredentialsFingerprint: want the token's digest, got empty")
	}
	if strings.Contains(fp, "sk-ant") {
		t.Errorf("CredentialsFingerprint leaked token material: %q", fp)
	}
	mod, ok := CredentialsModTime(home)
	if !ok {
		t.Error("CredentialsModTime: want the token file's mtime")
	}
	if credsMod, _ := CredentialsModTime(home); !credsMod.Equal(mod) {
		t.Error("CredentialsModTime is not stable")
	}

	// A token past its expiry is not valid, which is what arms the preflight.
	if AuthCredentialsValid(home, now.Add(366*24*time.Hour)) {
		t.Error("AuthCredentialsValid: an expired setup-token must read as invalid")
	}
}

// TestAuthHoldReleasedOnReMintedSetupToken is the behaviour that decides how
// long a parked fleet stays parked. Without a token-aware fingerprint, a
// rotation changes nothing the hold can see and the fleet only resumes when the
// 30-minute authHoldBackstop elapses.
func TestAuthHoldReleasedOnReMintedSetupToken(t *testing.T) {
	now := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
	home := t.TempDir()
	writeSetupToken(t, home, ClaudeSetupToken{
		Token: "sk-ant-oat01-failing", MintedAt: now, ExpiresAt: now.Add(365 * 24 * time.Hour),
	})
	recorded := CredentialsFingerprint(home)
	if recorded == "" {
		t.Fatal("precondition: want a fingerprint")
	}
	if AuthHoldReleased(home, now, recorded) {
		t.Error("the same token must not release the hold")
	}

	writeSetupToken(t, home, ClaudeSetupToken{
		Token: "sk-ant-oat01-rotated", MintedAt: now, ExpiresAt: now.Add(365 * 24 * time.Hour),
	})
	if !AuthHoldReleased(home, now, recorded) {
		t.Error("a re-minted token must release the hold")
	}

	// An expired replacement must NOT release it: the fleet is still dead, and
	// releasing would burn runs that all fail auth (the #1281 shape).
	writeSetupToken(t, home, ClaudeSetupToken{
		Token: "sk-ant-oat01-stale", MintedAt: now.Add(-400 * 24 * time.Hour), ExpiresAt: now.Add(-time.Hour),
	})
	if AuthHoldReleased(home, now, recorded) {
		t.Error("an expired replacement must not release the hold")
	}
}

// TestClaudeUsesSubscriptionOAuthThreeStates pins the preflight gate across the
// three credential states. The middle one is new and load-bearing: a managed
// token must still run the preflight (in its setup-token form), while an
// operator-supplied one must skip it entirely.
func TestClaudeUsesSubscriptionOAuthThreeStates(t *testing.T) {
	tests := []struct {
		name  string
		env   map[string]string
		token bool
		want  bool
	}{
		{"subscription oauth session", nil, false, true},
		{"agentloop-managed setup-token", nil, true, true},
		{
			name: "operator-supplied setup-token in the worker env",
			env:  map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "sk-ant-oat01-operator"},
			want: false,
		},
		{
			name:  "operator-supplied token wins even with a managed one on disk",
			env:   map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "sk-ant-oat01-operator"},
			token: true,
			want:  false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clearClaudeEnvOverrides(t)
			home := t.TempDir()
			t.Setenv("HOME", home)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			if tc.token {
				writeSetupToken(t, home, ClaudeSetupToken{
					Token: "sk-ant-oat01-managed", MintedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour),
				})
			}
			if got := claudeUsesSubscriptionOAuth(&Config{Agent: "claude"}); got != tc.want {
				t.Errorf("claudeUsesSubscriptionOAuth = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestClaudeAuthPreflightSetupTokenMode covers the mode-aware fast-fail. A live
// token passes; an expired one fails with copy that names a ROTATION, because
// `claude auth login` rewrites a file the token outranks and would leave the
// operator parked with no idea why.
func TestClaudeAuthPreflightSetupTokenMode(t *testing.T) {
	now := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)

	t.Run("live token passes with no session file at all", func(t *testing.T) {
		home := t.TempDir()
		writeSetupToken(t, home, ClaudeSetupToken{
			Token: "sk-ant-oat01-abc", MintedAt: now, ExpiresAt: now.Add(365 * 24 * time.Hour),
			ExpiresAtSource: ClaudeSetupTokenSourceOperator,
		})
		if err := claudeAuthPreflight(home, now); err != nil {
			t.Errorf("want nil, got %v", err)
		}
	})

	t.Run("live token passes despite a dead session file", func(t *testing.T) {
		home := t.TempDir()
		writeCredentials(t, home, mustJSON(t, map[string]any{
			"claudeAiOauth": map[string]any{"accessToken": "dead", "expiresAt": now.Add(-time.Hour).UnixMilli()},
		}))
		writeSetupToken(t, home, ClaudeSetupToken{
			Token: "sk-ant-oat01-abc", MintedAt: now, ExpiresAt: now.Add(365 * 24 * time.Hour),
		})
		if err := claudeAuthPreflight(home, now); err != nil {
			t.Errorf("want nil, got %v", err)
		}
	})

	t.Run("expired token fails with rotate copy", func(t *testing.T) {
		home := t.TempDir()
		writeSetupToken(t, home, ClaudeSetupToken{
			Token: "sk-ant-oat01-abc", MintedAt: now.Add(-400 * 24 * time.Hour),
			ExpiresAt: now.Add(-time.Hour), ExpiresAtSource: ClaudeSetupTokenSourceOperator,
		})
		err := claudeAuthPreflight(home, now)
		if err == nil {
			t.Fatal("want an error")
		}
		msg := err.Error()
		if !strings.Contains(msg, "claude setup-token") {
			t.Errorf("message must name the rotation command: %q", msg)
		}
		if strings.Contains(msg, "claude auth login") {
			t.Errorf("message must NOT send the operator through the OAuth reconnect flow: %q", msg)
		}
		if strings.Contains(msg, "sk-ant-oat01-abc") {
			t.Errorf("message leaked the token: %q", msg)
		}
	})

	t.Run("an estimated expiry still in the future does not fail fast", func(t *testing.T) {
		home := t.TempDir()
		writeSetupToken(t, home, ClaudeSetupToken{
			Token: "sk-ant-oat01-abc", MintedAt: now, ExpiresAt: now.Add(time.Hour),
			ExpiresAtSource: ClaudeSetupTokenSourceEstimated,
		})
		if err := claudeAuthPreflight(home, now); err != nil {
			t.Errorf("want nil, got %v", err)
		}
	})

	t.Run("an expired estimate says the date was a guess", func(t *testing.T) {
		home := t.TempDir()
		writeSetupToken(t, home, ClaudeSetupToken{
			Token: "sk-ant-oat01-abc", MintedAt: now.Add(-400 * 24 * time.Hour),
			ExpiresAt: now.Add(-time.Hour), ExpiresAtSource: ClaudeSetupTokenSourceEstimated,
		})
		err := claudeAuthPreflight(home, now)
		if err == nil {
			t.Fatal("want an error")
		}
		if !strings.Contains(err.Error(), "estimated") {
			t.Errorf("message must flag the estimate: %q", err.Error())
		}
	})
}

// TestBuildCmdEnvSetupTokenOverlay covers delivery: the acpx child must see
// CLAUDE_CODE_OAUTH_TOKEN from the managed store, an explicit operator value
// must win, and the token must never reach this process's own environment.
func TestBuildCmdEnvSetupTokenOverlay(t *testing.T) {
	// envValue reports the value the child would see for key, scanning from the
	// end because overlayEnv appends the overlay after os.Environ() and exec
	// takes the last occurrence. It returns "" for both an absent variable and
	// one present-but-empty, which are the same thing to the CLI — and
	// clearClaudeEnvOverrides leaves the override variables present and empty.
	envValue := func(env []string, key string) string {
		for i := len(env) - 1; i >= 0; i-- {
			if strings.HasPrefix(env[i], key+"=") {
				return strings.TrimPrefix(env[i], key+"=")
			}
		}
		return ""
	}

	t.Run("overlays the managed token onto the child env", func(t *testing.T) {
		clearClaudeEnvOverrides(t)
		home := t.TempDir()
		t.Setenv("HOME", home)
		writeSetupToken(t, home, ClaudeSetupToken{
			Token: "sk-ant-oat01-managed", MintedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour),
		})
		spec := StartSpec{Config: &Config{Agent: "claude"}}
		if got := envValue(spec.buildCmdEnv(), "CLAUDE_CODE_OAUTH_TOKEN"); got != "sk-ant-oat01-managed" {
			t.Errorf("CLAUDE_CODE_OAUTH_TOKEN = %q", got)
		}
	})

	t.Run("never enters this process's own environment", func(t *testing.T) {
		clearClaudeEnvOverrides(t)
		home := t.TempDir()
		t.Setenv("HOME", home)
		writeSetupToken(t, home, ClaudeSetupToken{
			Token: "sk-ant-oat01-managed", MintedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour),
		})
		spec := StartSpec{Config: &Config{Agent: "claude"}}
		_ = spec.buildCmdEnv()
		// os.Setenv here would publish a year-long credential to every
		// unrelated child process and to any os.Environ() dump — a leak the
		// outbound redaction boundary cannot undo after the fact.
		if v := os.Getenv("CLAUDE_CODE_OAUTH_TOKEN"); v != "" {
			t.Errorf("the token reached the parent environment: %q", v)
		}
	})

	t.Run("an explicit config env value wins", func(t *testing.T) {
		clearClaudeEnvOverrides(t)
		home := t.TempDir()
		t.Setenv("HOME", home)
		writeSetupToken(t, home, ClaudeSetupToken{
			Token: "sk-ant-oat01-managed", MintedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour),
		})
		spec := StartSpec{Config: &Config{
			Agent: "claude",
			Env:   map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "sk-ant-oat01-explicit"},
		}}
		if got := envValue(spec.buildCmdEnv(), "CLAUDE_CODE_OAUTH_TOKEN"); got != "sk-ant-oat01-explicit" {
			t.Errorf("CLAUDE_CODE_OAUTH_TOKEN = %q, want the operator's explicit value", got)
		}
	})

	t.Run("an operator value in the process env wins", func(t *testing.T) {
		clearClaudeEnvOverrides(t)
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "sk-ant-oat01-worker-secret")
		writeSetupToken(t, home, ClaudeSetupToken{
			Token: "sk-ant-oat01-managed", MintedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour),
		})
		spec := StartSpec{Config: &Config{Agent: "claude"}}
		if got := envValue(spec.buildCmdEnv(), "CLAUDE_CODE_OAUTH_TOKEN"); got != "sk-ant-oat01-worker-secret" {
			t.Errorf("CLAUDE_CODE_OAUTH_TOKEN = %q, want the worker Secret's value", got)
		}
	})

	t.Run("not injected for a non-claude agent", func(t *testing.T) {
		clearClaudeEnvOverrides(t)
		home := t.TempDir()
		t.Setenv("HOME", home)
		writeSetupToken(t, home, ClaudeSetupToken{
			Token: "sk-ant-oat01-managed", MintedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour),
		})
		spec := StartSpec{Config: &Config{Agent: "gemini"}}
		if v := envValue(spec.buildCmdEnv(), "CLAUDE_CODE_OAUTH_TOKEN"); v != "" {
			t.Errorf("a gemini run must not carry the Claude token: %q", v)
		}
	})

	t.Run("not injected when there is no managed token", func(t *testing.T) {
		clearClaudeEnvOverrides(t)
		t.Setenv("HOME", t.TempDir())
		spec := StartSpec{Config: &Config{Agent: "claude"}}
		if v := envValue(spec.buildCmdEnv(), "CLAUDE_CODE_OAUTH_TOKEN"); v != "" {
			t.Errorf("CLAUDE_CODE_OAUTH_TOKEN set with no token on disk: %q", v)
		}
	})
}

// TestClaudeSetupTokenExpiringSoonWindow pins the 30-day heads-up. Rotating a
// setup-token needs a browser and a subscription login, so the warning has to
// be long enough to schedule — the session's 7 days is long enough to react,
// which is a different problem.
func TestClaudeSetupTokenExpiringSoonWindow(t *testing.T) {
	if ClaudeSetupTokenExpiringSoonWindow != 30*24*time.Hour {
		t.Errorf("window = %v, want 30 days", ClaudeSetupTokenExpiringSoonWindow)
	}
	if claudeSetupTokenLifetime != 365*24*time.Hour {
		t.Errorf("lifetime = %v, want 365 days", claudeSetupTokenLifetime)
	}
}

// TestBuildCmdEnvClaudeHeadlessDefaults: a claude child gets the headless
// defaults (no background tasks, long Bash timeouts), an operator value wins,
// and other agents get none of them.
func TestBuildCmdEnvClaudeHeadlessDefaults(t *testing.T) {
	envValue := func(env []string, key string) (string, bool) {
		for i := len(env) - 1; i >= 0; i-- {
			if strings.HasPrefix(env[i], key+"=") {
				return strings.TrimPrefix(env[i], key+"="), true
			}
		}
		return "", false
	}
	for k := range claudeHeadlessEnv {
		if v, ok := os.LookupEnv(k); ok {
			t.Setenv(k, v)
			_ = os.Unsetenv(k)
		}
	}
	t.Setenv("HOME", t.TempDir())

	env := StartSpec{Config: &Config{Agent: "claude"}}.buildCmdEnv()
	for k, want := range claudeHeadlessEnv {
		if got, _ := envValue(env, k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}

	env = StartSpec{Config: &Config{Agent: "claude", Env: map[string]string{"BASH_DEFAULT_TIMEOUT_MS": "5000"}}}.buildCmdEnv()
	if got, _ := envValue(env, "BASH_DEFAULT_TIMEOUT_MS"); got != "5000" {
		t.Errorf("config value: BASH_DEFAULT_TIMEOUT_MS = %q, want the operator's 5000", got)
	}

	t.Setenv("CLAUDE_CODE_DISABLE_BACKGROUND_TASKS", "")
	env = StartSpec{Config: &Config{Agent: "claude"}}.buildCmdEnv()
	if got, _ := envValue(env, "CLAUDE_CODE_DISABLE_BACKGROUND_TASKS"); got != "" {
		t.Errorf("process env value: CLAUDE_CODE_DISABLE_BACKGROUND_TASKS = %q, want the operator's empty value", got)
	}

	env = StartSpec{Config: &Config{Agent: "gemini"}}.buildCmdEnv()
	if _, ok := envValue(env, "BASH_MAX_TIMEOUT_MS"); ok {
		t.Error("a gemini child got the claude headless env")
	}
}
