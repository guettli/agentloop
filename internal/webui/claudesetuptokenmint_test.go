package webui

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/agent"
)

// mintSuccessScreen is the token screen the real `claude setup-token` renders,
// transcribed from the shipped binary's own renderer:
//
//	Your OAuth token (valid for <duration>):
//	<token>
//	Store this token securely. You won't be able to see it again.
//	Use this token by setting: export CLAUDE_CODE_OAUTH_TOKEN=<token>
//
// The token is printed with a colour attribute, which is why one is included
// here: the ESC that ends it is the terminator the scrape relies on, and a
// fixture without it would not prove the scrape works on the real output.
func mintSuccessScreen(valid, token string) string {
	return "Your OAuth token (valid for " + valid + "):\r\n" +
		"\x1b[33m" + token + "\x1b[39m\r\n" +
		"Store this token securely. You won't be able to see it again.\r\n" +
		"Use this token by setting: export CLAUDE_CODE_OAUTH_TOKEN=<token>\r\n"
}

// mintSuccessScreenInkRendered is the same screen as the binary's TUI actually
// lays it out: every word positioned with a cursor-move escape instead of a
// space. Captured shape, verbatim, from the real pty output —
//
//	\x1b[2GThis\x1b[7Gwill\x1b[12Gguide\x1b[18Gyou\x1b[22Gthrough\x1b[30Glong-lived
//
// — which is why normalizePtyText strips whitespace as well as ANSI. A fixture
// that only ever prints real spaces cannot tell a working expiry parse from one
// that happens to agree with the test's own formatting.
func mintSuccessScreenInkRendered(token string) string {
	return "\x1b[2GYour\x1b[7GOAuth\x1b[13Gtoken\x1b[19G(valid\x1b[26Gfor\x1b[30G1\x1b[32Gyear):\r\r\n" +
		"\x1b[2G\x1b[33m" + token + "\x1b[39m\r\r\n" +
		"\x1b[2GStore\x1b[8Gthis\x1b[13Gtoken\x1b[19Gsecurely.\r\r\n"
}

// writeFakeMintClaude writes a stand-in `claude` that mimics `setup-token`: it
// prints the authorize URL as the OSC-8 hyperlink the real binary emits, then
// loops prompting for a code — printing success (the caller's payload bytes,
// read from a file so any escape sequence survives verbatim) on the expected
// code, and the real error banner plus a re-prompt on anything else.
//
// An empty payload makes the success path print nothing and linger, which is how
// the deadline path is exercised.
func writeFakeMintClaude(t *testing.T, wantCode, successPayload string) string {
	t.Helper()
	dir := t.TempDir()
	payload := filepath.Join(dir, "success.out")
	if err := os.WriteFile(payload, []byte(successPayload), 0o600); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "claude")
	body := fmt.Sprintf(`#!/bin/sh
echo "This will guide you through long-lived (1-year) auth token setup for your Claude account."
echo "Browser didn't open? Use the url below to sign in (c to copy)"
url="https://claude.com/cai/oauth/authorize?code=true&client_id=abc&response_type=code&scope=user:inference&code_challenge=xyz&state=st"
printf '\033]8;id=1hy9w6b;%%s\a%%s\033]8;;\a\n' "$url" "$url"
while true; do
  printf "Paste code here if prompted > "
  read code
  if [ "$code" = %q ]; then
    cat %q
    sleep 30
    exit 0
  fi
  echo "OAuth error: Invalid code. Please make sure the full code was copied"
  echo "Press Enter to retry."
done
`, wantCode, payload)
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return script
}

// newMintServer wires a Server whose claudeAuth runs the fake binary against a
// temp HOME, with the experimental gate open and a short code deadline so the
// timeout path does not cost the production 90 seconds.
func newMintServer(t *testing.T, now time.Time, wantCode, successPayload string) (*Server, string) {
	t.Helper()
	s, home := newSetupTokenServer(t, now)
	s.claudeAuth.binOverride = writeFakeMintClaude(t, wantCode, successPayload)
	s.claudeAuth.codeTimeout = 3 * time.Second
	return s, home
}

func mintStart(t *testing.T, s *Server) *httptest.ResponseRecorder {
	t.Helper()
	return authedAPI(t, s, http.MethodPost, "/api/v1/claude-auth/setup-token/start", "")
}

func mintCode(t *testing.T, s *Server, code string) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(map[string]string{"code": code})
	if err != nil {
		t.Fatal(err)
	}
	return authedAPI(t, s, http.MethodPost, "/api/v1/claude-auth/setup-token/code", string(body))
}

// TestMintRoundTrip is the happy path end to end through the real HTTP surface
// and a real subprocess under a real pty: start, scrape the URL, submit the code,
// and find the token in the store the AGENT reads. The round trip through
// agent.ReadClaudeSetupToken is the point — a 200 proves nothing about whether
// the fleet can authenticate.
func TestMintRoundTrip(t *testing.T) {
	now := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
	s, home := newMintServer(t, now, "goodcode", mintSuccessScreen("1 year", testSetupToken))

	w := mintStart(t, s)
	if w.Code != http.StatusOK {
		t.Fatalf("start returned %d, body=%s", w.Code, w.Body.String())
	}
	var start struct{ URL string }
	decode(t, w, &start)
	if !strings.Contains(start.URL, "oauth/authorize") {
		t.Fatalf("no authorize URL: %q", start.URL)
	}
	// The mint flow shares the scrape with the reconnect flow, so it inherits the
	// OSC-8 hyperlink problem and must inherit the fix too.
	if n := strings.Count(start.URL, "https://"); n != 1 {
		t.Fatalf("authorize URL carries %d URLs, want 1: %q", n, start.URL)
	}
	if strings.ContainsAny(start.URL, "\x1b\a\n") {
		t.Fatalf("authorize URL not clean: %q", start.URL)
	}

	w = mintCode(t, s, "goodcode")
	if w.Code != http.StatusOK {
		t.Fatalf("code returned %d, body=%s", w.Code, w.Body.String())
	}
	var st claudeAuthStatus
	decode(t, w, &st)
	if st.Mode != agent.ClaudeCredentialModeSetupToken {
		t.Errorf("mode = %q, want %q", st.Mode, agent.ClaudeCredentialModeSetupToken)
	}
	if !st.Connected || st.Expired {
		t.Errorf("a freshly minted token must report connected and unexpired: %+v", st)
	}
	// Sourced from the CLI, not estimated — the whole point of minting here
	// rather than pasting, and what the UI's "estimated" warning keys off.
	if st.ExpiresAtSource != agent.ClaudeSetupTokenSourceCLI {
		t.Errorf("expiresAtSource = %q, want %q", st.ExpiresAtSource, agent.ClaudeSetupTokenSourceCLI)
	}
	if want := now.Add(365 * 24 * time.Hour).Format(time.RFC3339); st.ExpiresAt != want {
		t.Errorf("expiresAt = %q, want %q", st.ExpiresAt, want)
	}

	tok, ok := agent.ReadClaudeSetupToken(home)
	if !ok {
		t.Fatal("the minted token did not reach the store the agent reads")
	}
	if tok.Token != testSetupToken {
		t.Errorf("stored token does not match what the CLI printed (len %d vs %d)", len(tok.Token), len(testSetupToken))
	}
	// The session must be gone, so a retry starts from a fresh Start.
	if s.claudeAuth.Status().InProgress {
		t.Error("the mint session was not cleared after completion")
	}
}

// TestMintExpiryComesFromTheCLI pins the parse of the validity line against the
// shipped renderer's closed vocabulary. The line is derived from the token's own
// expiry, so getting this right is what makes a minted record "cli" rather than a
// guess — and getting it wrong would put a confident date on a credential nobody
// checked.
func TestMintExpiryComesFromTheCLI(t *testing.T) {
	now := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name       string
		raw        string
		wantExpiry time.Time
		wantSource string
	}{
		{
			name:       "1 year is exactly 365 rounded days",
			raw:        mintSuccessScreen("1 year", testSetupToken),
			wantExpiry: now.Add(365 * 24 * time.Hour),
			wantSource: agent.ClaudeSetupTokenSourceCLI,
		},
		{
			name:       "a plain day count",
			raw:        mintSuccessScreen("364 days", testSetupToken),
			wantExpiry: now.Add(364 * 24 * time.Hour),
			wantSource: agent.ClaudeSetupTokenSourceCLI,
		},
		{
			name:       "the singular day the pluralizer emits",
			raw:        mintSuccessScreen("1 day", testSetupToken),
			wantExpiry: now.Add(24 * time.Hour),
			wantSource: agent.ClaudeSetupTokenSourceCLI,
		},
		{
			// Math.round(seconds/86400) < 1 means under twelve hours, so twelve
			// hours is the bound the CLI's own words imply — not a guess, and the
			// value that makes the UI shout instead of reassuring.
			name:       "less than a day records the implied upper bound",
			raw:        mintSuccessScreen("less than a day", testSetupToken),
			wantExpiry: now.Add(12 * time.Hour),
			wantSource: agent.ClaudeSetupTokenSourceCLI,
		},
		{
			name:       "the TUI rendering with cursor moves instead of spaces",
			raw:        mintSuccessScreenInkRendered(testSetupToken),
			wantExpiry: now.Add(365 * 24 * time.Hour),
			wantSource: agent.ClaudeSetupTokenSourceCLI,
		},
		{
			// A future CLI that reworks the screen must not cost the operator the
			// token they just consented to; it costs them only the sourced date.
			name:       "no validity line falls through to the labelled estimate",
			raw:        "\x1b[33m" + testSetupToken + "\x1b[39m\r\nStore this token securely.\r\n",
			wantExpiry: time.Time{},
			wantSource: agent.ClaudeSetupTokenSourceEstimated,
		},
		{
			name:       "an unparseable day count is not passed off as sourced",
			raw:        mintSuccessScreen("some days", testSetupToken),
			wantExpiry: time.Time{},
			wantSource: agent.ClaudeSetupTokenSourceEstimated,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gotExpiry, gotSource := mintedSetupTokenExpiry(tc.raw, now)
			if !gotExpiry.Equal(tc.wantExpiry) {
				t.Errorf("expiry = %v, want %v", gotExpiry, tc.wantExpiry)
			}
			if gotSource != tc.wantSource {
				t.Errorf("source = %q, want %q", gotSource, tc.wantSource)
			}
		})
	}
}

// TestMintWithoutAValidityLineIsStoredAsEstimated carries the fall-through all
// the way to the store and the status, so the "estimated" badge the SPA renders
// is driven by what actually got persisted.
func TestMintWithoutAValidityLineIsStoredAsEstimated(t *testing.T) {
	now := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
	payload := "\x1b[33m" + testSetupToken + "\x1b[39m\r\nStore this token securely.\r\n"
	s, home := newMintServer(t, now, "goodcode", payload)

	if w := mintStart(t, s); w.Code != http.StatusOK {
		t.Fatalf("start returned %d, body=%s", w.Code, w.Body.String())
	}
	w := mintCode(t, s, "goodcode")
	if w.Code != http.StatusOK {
		t.Fatalf("code returned %d, body=%s", w.Code, w.Body.String())
	}
	tok, ok := agent.ReadClaudeSetupToken(home)
	if !ok {
		t.Fatal("token not stored")
	}
	if tok.ExpiresAtSource != agent.ClaudeSetupTokenSourceEstimated {
		t.Errorf("expiresAtSource = %q, want %q", tok.ExpiresAtSource, agent.ClaudeSetupTokenSourceEstimated)
	}
	if want := now.Add(365 * 24 * time.Hour); !tok.ExpiresAt.Equal(want) {
		t.Errorf("expiresAt = %v, want the estimated %v", tok.ExpiresAt, want)
	}
}

// TestMintRejectsATokenTheCLIPrintedBadly covers the reason the scrape matches
// loosely and validates once: a prefix with nothing usable behind it is reported,
// not silently ignored until the deadline expires with no explanation.
func TestMintRejectsATokenTheCLIPrintedBadly(t *testing.T) {
	now := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
	s, home := newMintServer(t, now, "goodcode", mintSuccessScreen("1 year", "sk-ant-oat01-short"))

	if w := mintStart(t, s); w.Code != http.StatusOK {
		t.Fatalf("start returned %d, body=%s", w.Code, w.Body.String())
	}
	t0 := time.Now()
	w := mintCode(t, s, "goodcode")
	if w.Code == http.StatusOK {
		t.Fatalf("an unusable token must not be stored; got 200 body=%s", w.Body.String())
	}
	// Reported promptly, not after the deadline.
	if elapsed := time.Since(t0); elapsed >= s.claudeAuth.codeTimeout {
		t.Errorf("took %s — the flow waited out the deadline instead of reporting the bad token", elapsed)
	}
	if !strings.Contains(w.Body.String(), "not a usable setup-token") {
		t.Errorf("the error does not say what went wrong: %s", w.Body.String())
	}
	if _, ok := agent.ReadClaudeSetupToken(home); ok {
		t.Error("an unusable token was stored anyway")
	}
}

// TestMintBadCode: a rejected code must fail fast on the binary's error banner.
// The real binary re-prompts rather than exiting, so waiting on process exit
// would hang for the whole budget.
func TestMintBadCode(t *testing.T) {
	now := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
	s, home := newMintServer(t, now, "goodcode", mintSuccessScreen("1 year", testSetupToken))

	if w := mintStart(t, s); w.Code != http.StatusOK {
		t.Fatalf("start returned %d, body=%s", w.Code, w.Body.String())
	}
	t0 := time.Now()
	w := mintCode(t, s, "wrongcode")
	if w.Code == http.StatusOK {
		t.Fatalf("a rejected code must not report success: %s", w.Body.String())
	}
	if elapsed := time.Since(t0); elapsed >= s.claudeAuth.codeTimeout {
		t.Errorf("took %s — the flow hung instead of failing on the error banner", elapsed)
	}
	if _, ok := agent.ReadClaudeSetupToken(home); ok {
		t.Error("a token was stored despite the rejected code")
	}
	if s.claudeAuth.Status().InProgress {
		t.Error("the failed session was not cleared")
	}
}

// TestMintTimeout: a CLI that accepts the code and then prints nothing must give
// up on the deadline rather than hold the request open forever.
func TestMintTimeout(t *testing.T) {
	now := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
	s, home := newMintServer(t, now, "goodcode", "")

	if w := mintStart(t, s); w.Code != http.StatusOK {
		t.Fatalf("start returned %d, body=%s", w.Code, w.Body.String())
	}
	w := mintCode(t, s, "goodcode")
	if w.Code == http.StatusOK {
		t.Fatalf("a silent CLI must not report success: %s", w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "timed out") {
		t.Errorf("the error does not name the timeout: %s", w.Body.String())
	}
	if _, ok := agent.ReadClaudeSetupToken(home); ok {
		t.Error("a token was stored despite the timeout")
	}
	if s.claudeAuth.Status().InProgress {
		t.Error("the timed-out session was not cleared")
	}
}

// TestMintTokenNeverReachesResponseOrLogs is the containment test for the one
// place in the daemon that reads a credential out of terminal output. The token
// is worth a year of fleet access; the only place it may appear is the 0600 file.
func TestMintTokenNeverReachesResponseOrLogs(t *testing.T) {
	now := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
	s, _ := newMintServer(t, now, "goodcode", mintSuccessScreen("1 year", testSetupToken))

	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	startBody := mintStart(t, s).Body.String()
	okBody := mintCode(t, s, "goodcode").Body.String()
	// And through the error path, which is where the pty buffer gets quoted: a
	// submit with no session in flight, then a rejected code on a fresh session.
	noSessBody := mintCode(t, s, "goodcode").Body.String()
	if w := mintStart(t, s); w.Code != http.StatusOK {
		t.Fatalf("restart returned %d, body=%s", w.Code, w.Body.String())
	}
	badBody := mintCode(t, s, "wrongcode").Body.String()

	for name, body := range map[string]string{
		"start": startBody, "success": okBody, "no-session": noSessBody,
		"bad-code": badBody, "logs": logs.String(),
	} {
		if strings.Contains(body, testSetupToken) {
			t.Errorf("the %s output contains the token: %s", name, body)
		}
		// A prefix too — a truncated token is still most of a secret.
		if strings.Contains(body, testSetupToken[:24]) {
			t.Errorf("the %s output contains a token prefix: %s", name, body)
		}
	}
	// The log must still be useful: it is how an operator learns the rotation
	// landed and what the fleet is now authenticated with.
	if !strings.Contains(logs.String(), "minted and stored a long-lived claude setup-token") {
		t.Errorf("the mint was not logged at all: %s", logs.String())
	}
	if !strings.Contains(logs.String(), agent.ClaudeSetupTokenSourceCLI) {
		t.Errorf("the log omits where the expiry came from: %s", logs.String())
	}
}

// TestMintedTokenScrapeNeedsATerminator is the truncation guard. A pty read
// returns whatever has arrived and the success check is polled every 200ms, so
// the buffer genuinely can end mid-token — and storing that prefix would hand the
// fleet a credential that fails every run, with nothing anywhere saying why.
func TestMintedTokenScrapeNeedsATerminator(t *testing.T) {
	// Buffer ends exactly at the end of the token: not yet proven complete.
	partial := "Your OAuth token (valid for 1 year):\r\n\x1b[33m" + testSetupToken
	if got := scrapeMintedSetupToken(partial); got != "" {
		t.Errorf("scraped %q from a buffer that may still be mid-token", got)
	}
	// The colour reset and newline the real binary emits after it, and it is
	// done. (A lone ESC byte would not do: stripANSI removes it, leaving the
	// token at the end of the text again — still unproven.)
	if got := scrapeMintedSetupToken(partial + "\x1b[39m\r\n"); got != testSetupToken {
		t.Errorf("scrape = %q, want the whole token", got)
	}
	if got := scrapeMintedSetupToken("no token here\r\n"); got != "" {
		t.Errorf("scraped %q from output with no token", got)
	}
}

// TestMintedTokenScrapeNeedsTheRawBuffer pins the coupling that makes the success
// check work at all: redact() turns a setup-token into "[redacted]", so the
// session buffer must stay raw. If someone ever redacts on the way IN — which
// looks like a safety improvement — the flow stops succeeding and instead hangs
// until its deadline with the credential sitting right there in the output.
// redact() belongs on the error paths, and this test is why.
func TestMintedTokenScrapeNeedsTheRawBuffer(t *testing.T) {
	raw := mintSuccessScreen("1 year", testSetupToken)
	if got := scrapeMintedSetupToken(raw); got != testSetupToken {
		t.Fatalf("scrape of the raw buffer = %q, want the token", got)
	}
	redacted := redact(raw)
	if strings.Contains(redacted, testSetupToken) {
		t.Fatal("redact() no longer removes a setup-token; this test's premise is gone")
	}
	if got := scrapeMintedSetupToken(redacted); got != "" {
		t.Errorf("scrape of a redacted buffer = %q; it must not be able to succeed", got)
	}
}

// TestMintEndpointsGatedOff: the mint entry points are entry points, so they sit
// behind the same experimental gate as the paste path (Q3's dormancy
// requirement) and behind operator authentication.
func TestMintEndpointsGatedOff(t *testing.T) {
	now := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
	s, _ := newMintServer(t, now, "goodcode", mintSuccessScreen("1 year", testSetupToken))
	t.Setenv(claudeSetupTokenGateEnvVar, "")

	if w := mintStart(t, s); w.Code != http.StatusNotFound {
		t.Errorf("start with the gate closed returned %d, want 404 — body=%s", w.Code, w.Body.String())
	}
	if w := mintCode(t, s, "goodcode"); w.Code != http.StatusNotFound {
		t.Errorf("code with the gate closed returned %d, want 404 — body=%s", w.Code, w.Body.String())
	}
	// A value that is not the exact opt-in must not open it either: an operator
	// writing =0 means off, and a bare non-empty check would read it as on.
	t.Setenv(claudeSetupTokenGateEnvVar, "0")
	if w := mintStart(t, s); w.Code != http.StatusNotFound {
		t.Errorf("start with the gate set to 0 returned %d, want 404", w.Code)
	}
}

func TestMintEndpointsRequireAuth(t *testing.T) {
	now := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
	s, _ := newMintServer(t, now, "goodcode", mintSuccessScreen("1 year", testSetupToken))

	for _, target := range []string{
		"/api/v1/claude-auth/setup-token/start",
		"/api/v1/claude-auth/setup-token/code",
	} {
		r := httptest.NewRequest(http.MethodPost, target, strings.NewReader(`{"code":"x"}`))
		w := httptest.NewRecorder()
		s.mux.ServeHTTP(w, r)
		if w.Code != http.StatusUnauthorized {
			t.Errorf("%s unauthenticated returned %d, want 401 — body=%s", target, w.Code, w.Body.String())
		}
	}
}

// TestCodeSubmittedToTheWrongFlowIsRejected: the two flows share one session
// slot, and a code is issued by one specific consent screen. Feeding a mint code
// to the login flow would fail in a way that looks like Anthropic rejected it, so
// the mismatch is named instead.
func TestCodeSubmittedToTheWrongFlowIsRejected(t *testing.T) {
	now := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
	s, _ := newMintServer(t, now, "goodcode", mintSuccessScreen("1 year", testSetupToken))

	// A mint flow is in flight; the reconnect endpoint must refuse the code.
	if w := mintStart(t, s); w.Code != http.StatusOK {
		t.Fatalf("mint start returned %d, body=%s", w.Code, w.Body.String())
	}
	w := authedAPI(t, s, http.MethodPost, "/api/v1/claude-auth/code", `{"code":"goodcode"}`)
	if w.Code == http.StatusOK {
		t.Fatalf("the reconnect endpoint accepted a mint flow's code: %s", w.Body.String())
	}
	if !strings.Contains(w.Body.String(), flowSetupToken) {
		t.Errorf("the error does not name the flow that is actually running: %s", w.Body.String())
	}

	// And the other way round: a reconnect flow is in flight, mint must refuse.
	if w := authedAPI(t, s, http.MethodPost, "/api/v1/claude-auth/start", ""); w.Code != http.StatusOK {
		t.Fatalf("login start returned %d, body=%s", w.Code, w.Body.String())
	}
	w = mintCode(t, s, "goodcode")
	if w.Code == http.StatusOK {
		t.Fatalf("the mint endpoint accepted a reconnect flow's code: %s", w.Body.String())
	}
	if !strings.Contains(w.Body.String(), flowLogin) {
		t.Errorf("the error does not name the flow that is actually running: %s", w.Body.String())
	}
}

// TestMintCodeWithoutAStartIsRejected: nothing is in flight, so there is no pty
// to write to. The message has to say what to do rather than just fail.
func TestMintCodeWithoutAStartIsRejected(t *testing.T) {
	now := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
	s, _ := newMintServer(t, now, "goodcode", mintSuccessScreen("1 year", testSetupToken))

	w := mintCode(t, s, "goodcode")
	if w.Code == http.StatusOK {
		t.Fatalf("expected a failure with no flow in progress: %s", w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "start one first") {
		t.Errorf("the error does not tell the operator what to do: %s", w.Body.String())
	}
}

// TestMintFailureLogsThePtyTail: the prod timeout that motivated #1449 logged
// the outcome and nothing the CLI said, which left the cause unknowable. Both
// failing outcomes must carry the terminal tail — and neither may carry the
// authorization code, which the pty echoes into the buffer on both paths.
func TestMintFailureLogsThePtyTail(t *testing.T) {
	now := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)

	// Shaped like what the sign-in page hands the operator: code#state, with
	// both halves under secretRE's 40-character threshold.
	const realisticCode = "ac_01ABCDEFghijkl#AbCdEf0123456789"

	t.Run("timeout", func(t *testing.T) {
		s, _ := newMintServer(t, now, realisticCode, "")
		logs := captureLogs(t)

		if w := mintStart(t, s); w.Code != http.StatusOK {
			t.Fatalf("start returned %d, body=%s", w.Code, w.Body.String())
		}
		if w := mintCode(t, s, realisticCode); w.Code == http.StatusOK {
			t.Fatalf("a silent CLI must not report success: %s", w.Body.String())
		}

		out := logs.String()
		if !strings.Contains(out, "timed out waiting for the flow to accept the code") {
			t.Fatalf("the timeout was not logged: %s", out)
		}
		if !strings.Contains(out, `"pty_tail"`) {
			t.Fatalf("the timeout log carries no pty tail: %s", out)
		}
		// What the CLI was last waiting on is the whole point of the tail.
		if !strings.Contains(out, "Paste code here") {
			t.Errorf("the tail does not show the CLI's last output: %s", out)
		}
		if !strings.Contains(out, `"waited":"3s"`) {
			t.Errorf("the log does not say how long it waited: %s", out)
		}
		// The pty echoes the pasted code onto the newest line of the buffer,
		// which is always inside the tail window.
		for _, leak := range []string{realisticCode, "ac_01ABCDEFghijkl", "AbCdEf0123456789"} {
			if strings.Contains(out, leak) {
				t.Errorf("the log carries the authorization code (%q): %s", leak, out)
			}
		}
	})

	t.Run("rejected code", func(t *testing.T) {
		s, _ := newMintServer(t, now, "goodcode", mintSuccessScreen("1 year", testSetupToken))
		logs := captureLogs(t)

		if w := mintStart(t, s); w.Code != http.StatusOK {
			t.Fatalf("start returned %d, body=%s", w.Code, w.Body.String())
		}
		if w := mintCode(t, s, realisticCode); w.Code == http.StatusOK {
			t.Fatalf("a rejected code must not report success: %s", w.Body.String())
		}

		out := logs.String()
		if !strings.Contains(out, "the flow rejected the code") {
			t.Fatalf("the rejection was not logged: %s", out)
		}
		if !strings.Contains(out, "OAuth error") {
			t.Errorf("the tail does not show what the CLI said: %s", out)
		}
		// The token is not in this buffer (the fake CLI prints it only for the
		// right code), but the echoed authorization code is.
		for _, leak := range []string{realisticCode, "ac_01ABCDEFghijkl", "AbCdEf0123456789"} {
			if strings.Contains(out, leak) {
				t.Errorf("the log carries the authorization code (%q): %s", leak, out)
			}
		}
	})
}

// TestOversizedCodeIsRejectedBeforeThePty: a write to the pty blocks until the
// child reads it, and no deadline covers the submit phase (codeTimeout starts
// after it), so a pasted page of HTML would hold the single session slot until
// the reaper. Refuse it at the handler.
func TestOversizedCodeIsRejectedBeforeThePty(t *testing.T) {
	s, _ := newMintServer(t, time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC), "goodcode", "")
	if w := mintStart(t, s); w.Code != http.StatusOK {
		t.Fatalf("start returned %d, body=%s", w.Code, w.Body.String())
	}

	w := mintCode(t, s, strings.Repeat("A", maxAuthCodeLen+1))

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400, body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "about 90") {
		t.Errorf("the error does not say what a code looks like: %s", w.Body.String())
	}
	// Refused before the pty, so the session is still usable for a real code.
	if !s.claudeAuth.Status().InProgress {
		t.Error("the oversized paste killed the flow")
	}
}

// TestOneCodePerSession: the Enter is a separate write, so two submits racing on
// one pty would interleave two codes into one corrupt string that Anthropic can
// only reject — blaming the operator for the daemon's race. The card can send
// the second POST (its Enter handler stays live while the first is open).
func TestOneCodePerSession(t *testing.T) {
	s, _ := newMintServer(t, time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC), "goodcode", "")
	if w := mintStart(t, s); w.Code != http.StatusOK {
		t.Fatalf("start returned %d, body=%s", w.Code, w.Body.String())
	}

	if _, err := s.claudeAuth.currentSession(flowSetupToken); err != nil {
		t.Fatalf("the first submit was refused: %v", err)
	}
	_, err := s.claudeAuth.currentSession(flowSetupToken)

	if err == nil {
		t.Fatal("a second code was allowed onto the same pty")
	}
	if !strings.Contains(err.Error(), "already being verified") {
		t.Errorf("the error does not name the reason: %v", err)
	}
}

// mintSuccessScreenChunked is the layout that cost a real credential in prod
// (#1456): the renderer splits a long string into separately-coloured pieces,
// exactly as it emits the authorize URL as five segments, so the token's own
// bytes are interrupted mid-string.
func mintSuccessScreenChunked(token string) string {
	cut := len(token) - 29
	return "\x1b[2GYour\x1b[7GOAuth\x1b[13Gtoken\x1b[19G(valid\x1b[26Gfor\x1b[30G1\x1b[32Gyear):\r\r\n" +
		"\x1b[2G\x1b[38;5;246m" + token[:cut] + "\x1b[39m\x1b[38;5;246m" + token[cut:] + "\x1b[39m\r\r\n" +
		"\x1b[2GStore\x1b[8Gthis\x1b[13Gtoken\x1b[19Gsecurely.\r\r\n"
}

// TestScrapeFindsAChunkedToken: the prod failure. The CLI minted the token and
// printed it; the raw-bytes pattern saw a chunk boundary inside it and the
// daemon reported "the flow exited without completing", losing a credential the
// CLI shows once.
func TestScrapeFindsAChunkedToken(t *testing.T) {
	raw := mintSuccessScreenChunked(testSetupToken)

	got := scrapeMintedSetupToken(raw)

	if got != testSetupToken {
		t.Fatalf("scrape = %q, want the whole token", got)
	}
	// The near-miss is the dangerous one: a truncated chunk of 20+ characters
	// still satisfies the shape check, so it would be STORED as the fleet's
	// credential rather than reported.
	if err := validateSetupTokenShape(got); err != nil {
		t.Fatalf("the scraped token does not validate: %v", err)
	}
}

// TestScrapeStopsAtTheNewline: the token ends its line and the next line begins
// "Store this token securely", so joining across the newline would scrape prose
// into the credential. normalizePtyText (which the expiry prose needs) strips
// every newline and must not be used here.
func TestScrapeStopsAtTheNewline(t *testing.T) {
	// No space after the token, and the next line starts with token-alphabet
	// characters: the only thing separating them is the newline.
	raw := "\x1b[2G\x1b[33m" + testSetupToken + "\x1b[39m\r\n" + "Storethistokensecurely\r\n"

	if got := scrapeMintedSetupToken(raw); got != testSetupToken {
		t.Errorf("scrape = %q, want the token alone", got)
	}
	// And the same text with the newlines gone is what must NOT be scraped.
	if got := scrapeMintedSetupToken(normalizePtyText(raw)); got == testSetupToken {
		t.Error("the whitespace-stripped form scraped cleanly; this test's premise is gone")
	}
}

// TestMintScrapeDiagnosisNamesTheLayoutWithoutTheToken: a failed capture costs
// the operator a real year-long credential, so the one record it leaves has to
// be enough to fix the layout — and must not carry the token it is about.
func TestMintScrapeDiagnosisNamesTheLayoutWithoutTheToken(t *testing.T) {
	// A prefix broken by a chunk boundary: the case that produces no match at
	// all, so nothing but this record exists.
	raw := "\x1b[2G\x1b[33msk-ant-\x1b[39m\x1b[33moat01AAAABBBBCCCCDDDDEEEE\x1b[39m\r\n"

	diag := mintScrapeDiagnosis(raw)

	if diag == nil {
		t.Fatal("no diagnosis for output that printed a token")
	}
	rec := fmt.Sprint(diag...)
	for _, want := range []string{"prefix_in_raw", "prefix_in_stripped", "prefix_in_normalized", "stripped_run_len"} {
		if !strings.Contains(rec, want) {
			t.Errorf("the diagnosis is missing %s: %s", want, rec)
		}
	}
	if strings.Contains(rec, "AAAABBBB") {
		t.Errorf("the diagnosis carries token bytes: %s", rec)
	}
	// Ordinary failures need no extra record.
	if diag := mintScrapeDiagnosis("OAuth error: Invalid code\r\nPress Enter to retry.\r\n"); diag != nil {
		t.Errorf("diagnosed output that printed no token: %v", diag)
	}
}
