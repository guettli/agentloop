package agent

import (
	"os"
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

// TestClaudeUsesSubscriptionOAuth covers the guard that scopes the preflight to
// runs actually backed by the subscription OAuth token: a plain claude config
// uses it (true); a config env or process env carrying an API-key / OpenRouter
// override does not (false), so an API-key-only fleet with no .credentials.json
// is never falsely parked (issue #746 review).
func TestClaudeUsesSubscriptionOAuth(t *testing.T) {
	// Ensure a clean process env for the keys under test.
	for _, k := range claudeSubscriptionOAuthOverrideEnv {
		t.Setenv(k, "")
		_ = os.Unsetenv(k)
	}

	if !claudeUsesSubscriptionOAuth(nil) {
		t.Error("nil config with no override env should use subscription OAuth")
	}
	if !claudeUsesSubscriptionOAuth(&Config{Agent: "claude"}) {
		t.Error("plain claude config should use subscription OAuth")
	}

	// Override via the run's config env (the per-tool OpenRouter recipe).
	if claudeUsesSubscriptionOAuth(&Config{Agent: "claude", Env: map[string]string{"ANTHROPIC_BASE_URL": "https://openrouter.ai/api"}}) {
		t.Error("ANTHROPIC_BASE_URL in config env should disable the subscription-OAuth guard")
	}
	if claudeUsesSubscriptionOAuth(&Config{Agent: "claude", Env: map[string]string{"ANTHROPIC_API_KEY": "sk-test"}}) {
		t.Error("ANTHROPIC_API_KEY in config env should disable the subscription-OAuth guard")
	}

	// Override via the worker process env (a secret exported onto the worker).
	t.Setenv("ANTHROPIC_BASE_URL", "https://openrouter.ai/api")
	if claudeUsesSubscriptionOAuth(&Config{Agent: "claude"}) {
		t.Error("ANTHROPIC_BASE_URL in process env should disable the subscription-OAuth guard")
	}
}

// TestRunSkipsAuthPreflightForApiKeyBackend is the end-to-end guard for the
// #746 review BLOCKER: a "claude" run pointed at an API-key/OpenRouter backend
// has no .credentials.json, and must NOT be failed by the credential preflight —
// it must proceed to the acpx path. The stub bin stands in for a run that
// authenticates fine against the alternate backend.
func TestRunSkipsAuthPreflightForApiKeyBackend(t *testing.T) {
	dir := t.TempDir()
	cloneDir := filepath.Join(dir, "clone")
	if err := os.MkdirAll(cloneDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runDir := filepath.Join(dir, "run")
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// The stub drops a marker on the main (non-ensure) invocation: its presence
	// proves the run reached acpx, i.e. the preflight did NOT short-circuit.
	marker := filepath.Join(dir, "acpx-ran")
	stub := filepath.Join(dir, "fakeacpx")
	script := "#!/bin/sh\n" +
		"for a in \"$@\"; do if [ \"$a\" = \"ensure\" ]; then exit 0; fi; done\n" +
		"touch " + marker + "\n" +
		"exit 0\n"
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	// HOME has NO .credentials.json — the subscription token is absent.
	t.Setenv("HOME", dir)

	promptPath, err := WritePrompt(runDir, "PROMPT")
	if err != nil {
		t.Fatal(err)
	}
	spec := StartSpec{
		Bin:        stub,
		Config:     &Config{Agent: "claude", Env: map[string]string{"ANTHROPIC_BASE_URL": "https://openrouter.ai/api"}},
		CloneDir:   cloneDir,
		Session:    "agentloop-r-issue-1",
		PromptPath: promptPath,
		OutputPath: filepath.Join(runDir, OutputFile),
		StderrPath: filepath.Join(runDir, StderrFile),
	}
	// Run may return non-nil (the stub does not emit a real result), but the
	// point is that acpx RAN — the preflight must not have blocked it.
	_ = Run(t.Context(), spec)
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("acpx did not run — the auth preflight wrongly blocked an API-key backend: %v", err)
	}
	// And the staged result must not be our auth-preflight failure.
	if res, err := ReadResult(runDir); err == nil && IsAuthError(res) {
		t.Errorf("API-key backend run must not be staged as an auth failure, got errorKind=%q", res.ErrorKind)
	}
}

// TestRunReachesAcpxForRefreshableSubscriptionToken is the end-to-end half of
// the #1415 fix: a plain subscription-OAuth run whose accessToken has lapsed but
// whose refreshToken is still live must reach acpx, so Claude Code can renew the
// token in place. The unit test on claudeAuthPreflight alone would not catch a
// regression that reinstated a valid-only check at the Run() call site, because
// both other end-to-end cases here only cover the blocking paths.
func TestRunReachesAcpxForRefreshableSubscriptionToken(t *testing.T) {
	for _, k := range claudeSubscriptionOAuthOverrideEnv {
		t.Setenv(k, "")
		_ = os.Unsetenv(k)
	}
	dir := t.TempDir()
	cloneDir := filepath.Join(dir, "clone")
	if err := os.MkdirAll(cloneDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runDir := filepath.Join(dir, "run")
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dir, "acpx-ran")
	stub := filepath.Join(dir, "fakeacpx")
	script := "#!/bin/sh\n" +
		"for a in \"$@\"; do if [ \"$a\" = \"ensure\" ]; then exit 0; fi; done\n" +
		"touch " + marker + "\n" +
		"exit 0\n"
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", dir)
	now := time.Now()
	writeCredentials(t, dir, mustJSON(t, map[string]any{
		"claudeAiOauth": map[string]any{
			"accessToken":           "abc",
			"expiresAt":             now.Add(-2 * time.Hour).UnixMilli(),
			"refreshToken":          "refresh-abc",
			"refreshTokenExpiresAt": now.Add(20 * 24 * time.Hour).UnixMilli(),
		},
	}))

	promptPath, err := WritePrompt(runDir, "PROMPT")
	if err != nil {
		t.Fatal(err)
	}
	spec := StartSpec{
		Bin:        stub,
		Config:     &Config{Agent: "claude"},
		CloneDir:   cloneDir,
		Session:    "agentloop-r-issue-1",
		PromptPath: promptPath,
		OutputPath: filepath.Join(runDir, OutputFile),
		StderrPath: filepath.Join(runDir, StderrFile),
	}
	_ = Run(t.Context(), spec)
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("acpx did not run — the preflight blocked a refreshable credential, so the CLI could never renew it: %v", err)
	}
	if res, err := ReadResult(runDir); err == nil && IsAuthError(res) {
		t.Errorf("a refreshable credential must not be staged as an auth failure, got errorKind=%q", res.ErrorKind)
	}
}

// TestRunFailsFastForDeadSubscriptionToken is the positive end-to-end case: a
// plain "claude" run (subscription OAuth, no override env) with a missing token
// is stopped by the preflight before acpx runs, and the staged result is an
// auth failure — so the leader arms the auth hold instead of hanging (issue #746).
func TestRunFailsFastForDeadSubscriptionToken(t *testing.T) {
	for _, k := range claudeSubscriptionOAuthOverrideEnv {
		t.Setenv(k, "")
		_ = os.Unsetenv(k)
	}
	dir := t.TempDir()
	cloneDir := filepath.Join(dir, "clone")
	if err := os.MkdirAll(cloneDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runDir := filepath.Join(dir, "run")
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// This stub must never run: the preflight should stop the run before acpx.
	stub := filepath.Join(dir, "fakeacpx")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\necho 'acpx should not run' >&2\nexit 3\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", dir) // no .credentials.json written

	promptPath, err := WritePrompt(runDir, "PROMPT")
	if err != nil {
		t.Fatal(err)
	}
	spec := StartSpec{
		Bin:        stub,
		Config:     &Config{Agent: "claude"},
		CloneDir:   cloneDir,
		Session:    "agentloop-r-issue-1",
		PromptPath: promptPath,
		OutputPath: filepath.Join(runDir, OutputFile),
		StderrPath: filepath.Join(runDir, StderrFile),
	}
	if err := Run(t.Context(), spec); err == nil {
		t.Fatal("Run with a dead subscription token should return an error")
	}
	res, err := ReadResult(runDir)
	if err != nil {
		t.Fatalf("reading result: %v", err)
	}
	if res.Success {
		t.Error("a dead-token run must not be a success")
	}
	if !IsAuthError(res) {
		t.Errorf("staged result must classify as an auth error, got errorKind=%q msg=%q", res.ErrorKind, res.ErrorMessage)
	}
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

// TestClaudeAuthPreflightRefreshableIsLetThrough is the regression guard for
// issue #1415: an expired accessToken whose refreshToken is still live must NOT
// fail the preflight. Claude Code renews the accessToken from the refreshToken
// exactly when it has lapsed, so blocking the run here is what forced an
// interactive reconnect every ~8h and left an idle fleet unable to recover.
func TestClaudeAuthPreflightRefreshableIsLetThrough(t *testing.T) {
	home := t.TempDir()
	now := time.Now()
	writeCredentials(t, home, mustJSON(t, map[string]any{
		"claudeAiOauth": map[string]any{
			"accessToken":           "abc",
			"expiresAt":             now.Add(-2 * time.Hour).UnixMilli(),
			"refreshToken":          "refresh-abc",
			"refreshTokenExpiresAt": now.Add(20 * 24 * time.Hour).UnixMilli(),
		},
	}))
	if err := claudeAuthPreflight(home, now); err != nil {
		t.Fatalf("an expired accessToken with a live refreshToken must pass the preflight so the CLI can refresh: %v", err)
	}
}

// TestClaudeAuthPreflightRefreshTokenLapsed: once the refreshToken itself has
// expired there is no session left to renew from, so this is the genuine
// "an operator must reconnect" state and must still fail fast. The message names
// both expiries so the operator can see the whole session is gone, not just the
// short-lived accessToken.
func TestClaudeAuthPreflightRefreshTokenLapsed(t *testing.T) {
	home := t.TempDir()
	now := time.Now()
	writeCredentials(t, home, mustJSON(t, map[string]any{
		"claudeAiOauth": map[string]any{
			"accessToken":           "abc",
			"expiresAt":             now.Add(-30 * 24 * time.Hour).UnixMilli(),
			"refreshToken":          "refresh-abc",
			"refreshTokenExpiresAt": now.Add(-2 * time.Hour).UnixMilli(),
		},
	}))
	err := claudeAuthPreflight(home, now)
	if err == nil {
		t.Fatal("an expired refreshToken leaves no renewable session and must fail the preflight")
	}
	if !strings.Contains(err.Error(), "refreshToken expired at") {
		t.Errorf("message should name the lapsed refreshToken, got: %v", err)
	}
}

// TestClaudeAuthPreflightZeroExpiryWithLiveRefreshToken pins the #1415 decision
// for the one state the two rules overlap on: expiresAt<=0 (no usable
// accessToken) but a live refreshToken. Claude Code's OAuth provider takes its
// refresh path for any non-fresh accessToken — expiresAt<=0 included — so this
// is renewable and must be let through rather than treated as the 2026-09-03
// outage state, which is the same input WITHOUT a live refreshToken.
func TestClaudeAuthPreflightZeroExpiryWithLiveRefreshToken(t *testing.T) {
	home := t.TempDir()
	now := time.Now()
	writeCredentials(t, home, mustJSON(t, map[string]any{
		"claudeAiOauth": map[string]any{
			"accessToken":           "",
			"expiresAt":             0,
			"refreshToken":          "refresh-abc",
			"refreshTokenExpiresAt": now.Add(20 * 24 * time.Hour).UnixMilli(),
		},
	}))
	if err := claudeAuthPreflight(home, now); err != nil {
		t.Fatalf("expiresAt<=0 with a live refreshToken is renewable and must pass the preflight: %v", err)
	}
}

// TestClaudeAuthPreflightZeroExpiryNamesTheDeadSession: the outage state's
// message must say the session is gone too, not just that the expiry is zero, so
// the operator is not left guessing whether a retry could help.
func TestClaudeAuthPreflightZeroExpiryNamesTheDeadSession(t *testing.T) {
	home := t.TempDir()
	writeCredentials(t, home, []byte(`{"claudeAiOauth":{"accessToken":"","refreshToken":"","expiresAt":0,"subscriptionType":"max"}}`))
	err := claudeAuthPreflight(home, time.Now())
	if err == nil {
		t.Fatal("zero-expiry credentials with no refreshToken must fail the preflight")
	}
	if !strings.Contains(err.Error(), "no live refreshToken") {
		t.Errorf("message should say there is nothing left to renew from, got: %v", err)
	}
}

// TestAuthCredentialsRefreshable covers the predicate directly, including the
// two states that must NOT be read as refreshable: a missing refreshToken, and a
// refreshTokenExpiresAt that is absent (<=0). Absent is not "never expires" —
// guessing there would hand a dead token to a run (AGENTS.md: fail, don't guess).
func TestAuthCredentialsRefreshable(t *testing.T) {
	now := time.Now()
	past := now.Add(-time.Hour).UnixMilli()
	future := now.Add(20 * 24 * time.Hour).UnixMilli()
	for _, tc := range []struct {
		name  string
		oauth map[string]any
		want  bool
	}{
		{"live refresh token", map[string]any{"expiresAt": past, "refreshToken": "r", "refreshTokenExpiresAt": future}, true},
		{"expired refresh token", map[string]any{"expiresAt": past, "refreshToken": "r", "refreshTokenExpiresAt": past}, false},
		{"no refresh token", map[string]any{"expiresAt": past, "refreshTokenExpiresAt": future}, false},
		// Absent/zero refreshTokenExpiresAt with a refreshToken present is
		// REFRESHABLE (#1427). The credential the Reconnect-Claude flow actually
		// writes has no such field, so reading absent as "not refreshable" made
		// #1415's fix inert and parked the fleet every ~8h. The CLI is allowed to
		// try; a genuinely dead session fails fast as authentication_failed.
		{"refresh expiry absent", map[string]any{"expiresAt": past, "refreshToken": "r"}, true},
		{"refresh expiry zero", map[string]any{"expiresAt": past, "refreshToken": "r", "refreshTokenExpiresAt": 0}, true},
		// Still NOT refreshable without a refreshToken, even with the field absent:
		// absence of metadata is tolerated, absence of the token itself is not.
		{"no refresh token and expiry absent", map[string]any{"expiresAt": past}, false},
		// ...and absent metadata does NOT rescue the pathological expiresAt<=0
		// state a failed silent refresh leaves behind (dead on 2026-08-25). Only
		// a real, lapsed accessToken expiry is trusted.
		{"zero access expiry and refresh expiry absent", map[string]any{"expiresAt": 0, "refreshToken": "r"}, false},
		// Strict After: an expiry exactly at now is already gone, matching
		// AuthCredentialsValid's boundary so the two predicates cannot disagree.
		{"refresh expiry exactly now", map[string]any{"expiresAt": past, "refreshToken": "r", "refreshTokenExpiresAt": now.UnixMilli()}, false},
		// expiresAt<=0 does not block refreshability: Claude Code takes its
		// refresh path for that state just as for a past expiry.
		{"zero access expiry with live refresh token", map[string]any{"expiresAt": 0, "refreshToken": "r", "refreshTokenExpiresAt": future}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			writeCredentials(t, home, mustJSON(t, map[string]any{"claudeAiOauth": tc.oauth}))
			if got := AuthCredentialsRefreshable(home, now); got != tc.want {
				t.Errorf("AuthCredentialsRefreshable = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestAuthCredentialsRefreshableNoCredentials: a missing file is not refreshable
// (and must not panic), matching AuthCredentialsValid's never-fails contract.
func TestAuthCredentialsRefreshableNoCredentials(t *testing.T) {
	if AuthCredentialsRefreshable(t.TempDir(), time.Now()) {
		t.Error("a home with no .credentials.json must not be reported refreshable")
	}
	if AuthCredentialsRefreshable("", time.Now()) {
		t.Error("an empty home must not be reported refreshable")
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
//
// The empty "refreshToken" in the fixture is load-bearing since #1415: an
// expiresAt<=0 credential that still carries a live refreshToken is refreshable
// and is deliberately let through (see
// TestClaudeAuthPreflightZeroExpiryWithLiveRefreshToken). What makes this the
// genuine outage state is that there is nothing left to renew from.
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
	if !strings.Contains(res.ErrorMessage, "no readable claudeAiOauth token") {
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
