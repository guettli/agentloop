package webui

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/runstore"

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
// here: the scrape renders the screen, so the escapes around and inside the
// token are exactly what a fixture has to carry to resemble the real output.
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
	// newSetupTokenServer already stubs verifyToken: a real verification is one
	// real API request. The staging and promotion behaviour is covered by
	// TestMintStagesTheTokenBeforeVerifying and its siblings.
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
	if !strings.Contains(logs.String(), "verified and stored a long-lived claude setup-token") {
		t.Errorf("the mint was not logged at all: %s", logs.String())
	}
	if !strings.Contains(logs.String(), agent.ClaudeSetupTokenSourceCLI) {
		t.Errorf("the log omits where the expiry came from: %s", logs.String())
	}
}

// TestMintedTokenScrapeWaitsForAFinishedScreen: the scrape reads a RENDERED row,
// so completeness is "the CLI printed something after it" rather than "one more
// byte arrived". A pty read can stop mid-token, and a 20+ character truncation
// satisfies validateSetupTokenShape — it would be stored as the fleet's
// credential, with the real token unrecoverable (#1456).
func TestMintedTokenScrapeWaitsForAFinishedScreen(t *testing.T) {
	// Up to and including the token, nothing after it: may still be mid-write.
	partial := "Your OAuth token (valid for 1 year):\r\n\x1b[33m" + testSetupToken
	if got := scrapeMintedSetupToken(partial); got != "" {
		t.Errorf("scraped %q from a screen whose last row is the token", got)
	}
	// The whole token, with the rest of the screen drawn after it.
	if got := scrapeMintedSetupToken(partial + "\x1b[39m\r\nStore this token securely.\r\n"); got != testSetupToken {
		t.Errorf("scrape = %q, want the whole token", got)
	}
	if got := scrapeMintedSetupToken("no token here\r\nand none here\r\n"); got != "" {
		t.Errorf("scraped %q from output with no token", got)
	}
}

// TestMintedTokenScrapeReadsAColourSplitToken is the regression test for the
// layout that cost a credential in prod: a pattern over the raw stream stops at
// the token's own colour change, and one over the stripped stream joins the next
// row onto it. Replaying the screen does neither.
func TestMintedTokenScrapeReadsAColourSplitToken(t *testing.T) {
	cut := len(testSetupToken) - 17
	raw := "\x1b[2GYour\x1b[7GOAuth\x1b[13Gtoken:\r\r\n" +
		"\x1b[2G\x1b[38;5;246m" + testSetupToken[:cut] +
		"\x1b[39m\x1b[38;5;246m" + testSetupToken[cut:] + "\x1b[39m\r\r\n" +
		"\x1b[2GStore\x1b[8Gthis\x1b[13Gtoken\x1b[19Gsecurely.\r\r\n"

	got := scrapeMintedSetupToken(raw)

	if got != testSetupToken {
		t.Fatalf("scrape = %q, want the whole token", got)
	}
	if err := validateSetupTokenShape(got); err != nil {
		t.Fatalf("the scraped token does not validate: %v", err)
	}
}

// TestMintedTokenScrapeSurvivesCellElision: the renderer omits any cell whose
// character already matches the screen, which is what defeats every pattern over
// the stream — a token comes out one character short and still shape-valid. A
// replay is immune by construction, because an omitted cell is one the screen
// already has right. This test asserts that property rather than trusting it.
func TestMintedTokenScrapeSurvivesCellElision(t *testing.T) {
	const col = 2
	full := "\x1b[2G\x1b[33m" + testSetupToken + "\x1b[39m\r\r\n"
	// A repaint that re-sends only the first and last few cells of the token,
	// jumping over the middle with CHA exactly as the renderer does.
	keep := 6
	repaint := "\x1b[1A\x1b[" + itoa(col) + "G" + testSetupToken[:keep] +
		"\x1b[" + itoa(col+len(testSetupToken)-keep) + "G" + testSetupToken[len(testSetupToken)-keep:] + "\r\r\n"

	got := scrapeMintedSetupToken(full + repaint + "Store this token securely.\r\n")

	if got != testSetupToken {
		t.Fatalf("scrape = %q, want the whole token despite the elided repaint", got)
	}
}

// TestMintedTokenScrapeRefusesAnUnreadableScreen: every condition the scrape
// checks must fail closed, because the alternative is storing a credential that
// cannot work while the real one is already gone.
func TestMintedTokenScrapeRefusesAnUnreadableScreen(t *testing.T) {
	tail := "\x1b[39m\r\nStore this token securely.\r\n"

	for name, raw := range map[string]string{
		"a sequence the replay does not implement": "\x1b[2G\x1b[2L" + testSetupToken + tail,
		"two different candidates": "\x1b[2G" + testSetupToken + "\r\n" +
			"\x1b[2G" + testSetupToken[:len(testSetupToken)-4] + tail,
	} {
		if got := scrapeMintedSetupToken(raw); got != "" {
			t.Errorf("%s: scraped %q, want nothing", name, got)
		}
	}
}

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

// itoa keeps the escape-sequence fixtures above readable.
func itoa(n int) string { return strconv.Itoa(n) }

// TestMintStagesTheTokenBeforeVerifying is the property that answers #1456's
// real cost: the CLI prints a minted token once, so a verification that rejects
// it must not be able to lose it. The staged copy is written before anything can
// say no.
func TestMintStagesTheTokenBeforeVerifying(t *testing.T) {
	now := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
	s, home := newMintServer(t, now, "goodcode", mintSuccessScreen("1 year", testSetupToken))
	s.claudeAuth.verifyToken = func(context.Context, string) error {
		return fmt.Errorf("%w: 401 OAuth access token is invalid", errTokenRejected)
	}

	if w := mintStart(t, s); w.Code != http.StatusOK {
		t.Fatalf("start returned %d, body=%s", w.Code, w.Body.String())
	}
	w := mintCode(t, s, "goodcode")

	if w.Code == http.StatusOK {
		t.Fatalf("an unverified token reported success: %s", w.Body.String())
	}
	// Not the fleet's credential...
	if _, ok := agent.ReadClaudeSetupToken(home); ok {
		t.Error("an unverified token became the active credential")
	}
	// ...but not lost either.
	staged := stagedTokens(t, home)
	if len(staged) != 1 {
		t.Fatalf("staged %d tokens, want 1; a one-time credential was destroyed", len(staged))
	}
	if staged[0].Token != testSetupToken {
		t.Error("the staged record does not hold the minted token")
	}
	// And the operator is told where it is, without being shown it.
	if !strings.Contains(w.Body.String(), agent.ClaudeStagedSetupTokenDir(home)) {
		t.Errorf("the error does not say where the token is: %s", w.Body.String())
	}
	if strings.Contains(w.Body.String(), testSetupToken[:24]) {
		t.Errorf("the error echoes the token: %s", w.Body.String())
	}
}

// TestMintPromotesAVerifiedToken: the happy path clears the staged copy, so a
// duplicate of a live credential does not linger on disk.
func TestMintPromotesAVerifiedToken(t *testing.T) {
	now := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
	s, home := newMintServer(t, now, "goodcode", mintSuccessScreen("1 year", testSetupToken))

	var verified string
	s.claudeAuth.verifyToken = func(_ context.Context, token string) error {
		verified = token
		return nil
	}

	if w := mintStart(t, s); w.Code != http.StatusOK {
		t.Fatalf("start returned %d, body=%s", w.Code, w.Body.String())
	}
	if w := mintCode(t, s, "goodcode"); w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}

	if verified != testSetupToken {
		t.Error("the token was stored without being verified")
	}
	stored, ok := agent.ReadClaudeSetupToken(home)
	if !ok || stored.Token != testSetupToken {
		t.Error("the verified token did not become the active credential")
	}
	if n := len(stagedTokens(t, home)); n != 0 {
		t.Errorf("%d staged copies of a live credential were left behind", n)
	}
}

// stagedTokens reads every staged record, so a test can assert on how many
// exist as well as what they hold.
func stagedTokens(t *testing.T, home string) []agent.ClaudeSetupToken {
	t.Helper()
	entries, err := os.ReadDir(agent.ClaudeStagedSetupTokenDir(home))
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatal(err)
	}
	var out []agent.ClaudeSetupToken
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		rec, ok := agent.ReadStagedClaudeSetupToken(filepath.Join(agent.ClaudeStagedSetupTokenDir(home), e.Name()))
		if !ok {
			t.Errorf("staged file %s does not read back", e.Name())
			continue
		}
		out = append(out, rec)
	}
	return out
}

// TestStagedTokensStayOutOfTheCredentialArchive: runstore packs the whole of
// $HOME/.claude into the blob served to every PV-free worker. An unverified --
// possibly API-rejected -- token must not ride along, which is why staging lives
// outside that directory.
func TestStagedTokensStayOutOfTheCredentialArchive(t *testing.T) {
	home := t.TempDir()
	rec, err := agent.NewClaudeSetupToken(testSetupToken, time.Now(), time.Time{}, agent.ClaudeSetupTokenSourceEstimated)
	if err != nil {
		t.Fatal(err)
	}
	path, err := agent.WriteStagedClaudeSetupToken(home, rec)
	if err != nil {
		t.Fatal(err)
	}

	for _, entry := range runstore.CredentialEntries {
		if strings.HasPrefix(path, filepath.Join(home, entry)) {
			t.Errorf("staged token %s is inside the credential entry %q, which is shipped to every worker", path, entry)
		}
	}
	// And it really is where we think it is.
	if !strings.HasPrefix(path, agent.ClaudeStagedSetupTokenDir(home)) {
		t.Errorf("staged token %s is not under %s", path, agent.ClaudeStagedSetupTokenDir(home))
	}
}

// TestStagingNeverOverwrites: a second mint must not replace the token a
// previous failure promised was not lost.
func TestStagingNeverOverwrites(t *testing.T) {
	home := t.TempDir()
	now := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
	first, err := agent.NewClaudeSetupToken(testSetupToken, now, time.Time{}, agent.ClaudeSetupTokenSourceEstimated)
	if err != nil {
		t.Fatal(err)
	}
	second, err := agent.NewClaudeSetupToken(testSetupToken[:len(testSetupToken)-2]+"ZZ", now, time.Time{}, agent.ClaudeSetupTokenSourceEstimated)
	if err != nil {
		t.Fatal(err)
	}

	p1, err := agent.WriteStagedClaudeSetupToken(home, first)
	if err != nil {
		t.Fatal(err)
	}
	p2, err := agent.WriteStagedClaudeSetupToken(home, second)
	if err != nil {
		t.Fatal(err)
	}

	if p1 == p2 {
		t.Fatalf("the second capture reused %s and destroyed the first", p1)
	}
	if n := len(stagedTokens(t, home)); n != 2 {
		t.Errorf("%d staged tokens, want both", n)
	}
	// Removing by value takes only the matching one.
	removed, err := agent.RemoveStagedSetupTokenFiles(home, func(data []byte) bool {
		return holdsTokenInAnyLayout(string(data), first.Token)
	})
	if err != nil {
		t.Fatal(err)
	}
	if removed != 1 {
		t.Errorf("removed %d, want 1", removed)
	}
	if n := len(stagedTokens(t, home)); n != 1 {
		t.Errorf("%d staged tokens left, want the unmatched one", n)
	}
}

// TestMintKeepsTheRawCaptureWhenItCannotRead: refusing an unreadable screen is
// right, but the operator has just spent a one-time credential and those bytes
// are the only copy of it. Fail-closed must not also mean fail-destructive.
func TestMintKeepsTheRawCaptureWhenItCannotRead(t *testing.T) {
	now := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
	// CSI b (REP) is structural and not implemented, so the replay records it
	// and the scrape refuses the whole screen.
	payload := "\x1b[3b" + mintSuccessScreen("1 year", testSetupToken)
	s, home := newMintServer(t, now, "goodcode", payload)

	if w := mintStart(t, s); w.Code != http.StatusOK {
		t.Fatalf("start returned %d, body=%s", w.Code, w.Body.String())
	}
	w := mintCode(t, s, "goodcode")

	if w.Code == http.StatusOK {
		t.Fatalf("an unreadable screen reported success: %s", w.Body.String())
	}
	if _, ok := agent.ReadClaudeSetupToken(home); ok {
		t.Fatal("a token from an unreadable screen became the credential")
	}
	// The bytes are kept, and the operator is told where.
	entries, err := os.ReadDir(agent.ClaudeStagedSetupTokenDir(home))
	if err != nil {
		t.Fatalf("nothing was staged: %v", err)
	}
	var capture string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".pty") {
			capture = filepath.Join(agent.ClaudeStagedSetupTokenDir(home), e.Name())
		}
	}
	if capture == "" {
		t.Fatalf("the raw capture was not kept; the credential was destroyed. staged: %v", entries)
	}
	raw, err := os.ReadFile(capture)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), testSetupToken) {
		t.Error("the kept capture does not contain the token the CLI printed")
	}
	if !strings.Contains(w.Body.String(), capture) {
		t.Errorf("the error does not say where the capture is: %s", w.Body.String())
	}
	if info, err := os.Stat(capture); err == nil && info.Mode().Perm() != 0o600 {
		t.Errorf("the capture is mode %v, want 0600", info.Mode().Perm())
	}
}

// TestMintedTokenScrapeRefusesATokenAtTheLastColumn: a run that reaches the
// right-hand edge may continue on the next row, and joining rows is how a
// credential acquires foreign text. The guard was previously unpinned by any
// test.
func TestMintedTokenScrapeRefusesATokenAtTheLastColumn(t *testing.T) {
	// Positioned so the token ends exactly at the last column.
	col := ptyCols - len(testSetupToken) + 1
	atEdge := "first row\r\n\x1b[" + strconv.Itoa(col) + "G" + testSetupToken + "\r\nStore this token securely.\r\n"

	if got := scrapeMintedSetupToken(atEdge); got != "" {
		t.Errorf("scraped %q from a row that runs to the screen edge", got)
	}

	// One column earlier, the same screen is readable: the guard is about the
	// edge, not about long tokens.
	inside := "first row\r\n\x1b[" + strconv.Itoa(col-1) + "G" + testSetupToken + "\r\nStore this token securely.\r\n"
	if got := scrapeMintedSetupToken(inside); got != testSetupToken {
		t.Errorf("scrape = %q, want the token when it stops short of the edge", got)
	}
}

// stagedFiles lists every file in the staging directory, so a test can assert
// that nothing holding a live credential is left behind.
func stagedFiles(t *testing.T, home string) []string {
	t.Helper()
	entries, err := os.ReadDir(agent.ClaudeStagedSetupTokenDir(home))
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// TestStagedCapturesAreRemovedOnceTheTokenIsLive is the leak this file keeps
// re-growing: a refused mint leaves the token in a raw capture and its rendered
// sidecar, and an operator who recovers it from there and pastes it would leave
// the LIVE credential sitting in cleartext outside the credential store.
func TestStagedCapturesAreRemovedOnceTheTokenIsLive(t *testing.T) {
	now := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
	// A screen the replay refuses (CSI b is structural and unimplemented) whose
	// token is ALSO split by its own colour change — the real #1456 layout. A
	// contiguous fixture here would share the blind spot that let the raw
	// capture survive cleanup for three rounds: the bytes never spell the token
	// out, so a contiguous match cannot find it.
	cut := len(testSetupToken) - 17
	payload := "\x1b[3bYour OAuth token (valid for 1 year):\r\n" +
		"\x1b[38;5;246m" + testSetupToken[:cut] +
		"\x1b[39m\x1b[38;5;246m" + testSetupToken[cut:] + "\x1b[39m\r\n" +
		"Store this token securely.\r\n"
	s, home := newMintServer(t, now, "goodcode", payload)
	if w := mintStart(t, s); w.Code != http.StatusOK {
		t.Fatalf("start returned %d, body=%s", w.Code, w.Body.String())
	}
	if w := mintCode(t, s, "goodcode"); w.Code == http.StatusOK {
		t.Fatal("an unreadable screen reported success")
	}
	before := stagedFiles(t, home)
	if len(before) == 0 {
		t.Fatal("nothing was staged for a refused capture")
	}
	// The sidecar is what makes the capture recoverable by a human.
	var sidecar bool
	for _, n := range before {
		if strings.HasSuffix(n, ".screen.txt") {
			sidecar = true
			body, err := os.ReadFile(filepath.Join(agent.ClaudeStagedSetupTokenDir(home), n))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(body), testSetupToken) {
				t.Error("the rendered sidecar does not show the token")
			}
		}
	}
	if !sidecar {
		t.Errorf("no rendered sidecar was written: %v", before)
	}

	// The operator recovers the token and pastes it.
	if w := postSetupToken(t, s, testSetupToken, ""); w.Code != http.StatusOK {
		t.Fatalf("the recovered token was not accepted: %s", w.Body.String())
	}

	for _, n := range stagedFiles(t, home) {
		body, err := os.ReadFile(filepath.Join(agent.ClaudeStagedSetupTokenDir(home), n))
		if err != nil {
			continue
		}
		// Checked the way the credential can actually be recovered — stripped of
		// everything outside the token's alphabet — not just contiguously.
		if holdsTokenInAnyLayout(string(body), testSetupToken) {
			t.Errorf("%s still holds the now-live credential", n)
		}
	}
}

// testANSI is an independent escape matcher, so this test does not check the
// production code with the production code. Deliberately cruder: drop anything
// from ESC to the first letter, then drop whitespace.
var testANSI = regexp.MustCompile(`\x1b[^a-zA-Z]*[a-zA-Z]`)

// holdsTokenInAnyLayout mirrors how a credential is actually recoverable from
// terminal bytes: remove the escape sequences, close up the whitespace, look.
func holdsTokenInAnyLayout(content, token string) bool {
	flat := testANSI.ReplaceAllString(content, "")
	flat = strings.Map(func(r rune) rune {
		if r == ' ' || r == '\t' || r == '\r' || r == '\n' {
			return -1
		}
		return r
	}, flat)
	return strings.Contains(content, token) || strings.Contains(flat, token)
}

// TestMintKeepsTheCaptureWhenTheTokenFormatIsUnknown is the regression test for
// the credential lost on 2026-10-05.
//
// The CLI printed a token whose prefix the daemon did not recognise. The scrape
// found nothing — correct, it could not know what it was looking at — but the
// capture that exists to preserve exactly that situation was gated on the same
// prefix check and never fired, so the bytes were discarded and a year-long
// credential went with them. The capture must not share a premise with the thing
// it catches.
func TestMintKeepsTheCaptureWhenTheTokenFormatIsUnknown(t *testing.T) {
	now := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
	// A shape nothing in the daemon knows: not sk-ant-oat anything.
	const futureToken = "sk-ant-zzz42-AAAABBBBCCCCDDDDEEEEFFFFGGGGHHHH_iiii"
	s, home := newMintServer(t, now, "goodcode", mintSuccessScreen("1 year", futureToken))

	if w := mintStart(t, s); w.Code != http.StatusOK {
		t.Fatalf("start returned %d, body=%s", w.Code, w.Body.String())
	}
	w := mintCode(t, s, "goodcode")

	if w.Code == http.StatusOK {
		t.Fatalf("a token of unknown shape was accepted: %s", w.Body.String())
	}
	if _, ok := agent.ReadClaudeSetupToken(home); ok {
		t.Error("a token of unknown shape became the credential")
	}

	// The bytes survive, with the unrecognised token in them, and the operator
	// is told where — the whole point.
	var capture string
	for _, n := range stagedFiles(t, home) {
		if strings.HasSuffix(n, ".pty") {
			capture = filepath.Join(agent.ClaudeStagedSetupTokenDir(home), n)
		}
	}
	if capture == "" {
		t.Fatalf("nothing was kept; the credential was destroyed. staged: %v", stagedFiles(t, home))
	}
	raw, err := os.ReadFile(capture)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), futureToken) {
		t.Error("the kept capture does not contain what the CLI printed")
	}
	if !strings.Contains(w.Body.String(), capture) {
		t.Errorf("the error does not say where the bytes are: %s", w.Body.String())
	}
	// And the readable copy shows it too, since that is what a human reads.
	sidecar, err := os.ReadFile(strings.TrimSuffix(capture, ".pty") + ".screen.txt")
	if err != nil {
		t.Fatalf("no readable copy: %v", err)
	}
	if !strings.Contains(string(sidecar), futureToken) {
		t.Error("the readable copy does not show the token")
	}
}

// TestMintErrorNamesOnlyFilesThatExist: a failure message pointing at a file
// that is not there turns a safety net into false hope, and the sidecar is
// best-effort — so it must be named only when it was actually written.
//
// The sidecar's name is derived from the pinned clock, so a directory planted at
// that path makes its write fail deterministically. A screen that renders to
// nothing would be the other way in, but a real flow has always drawn the prompt
// by the time a code can be submitted, so this is the reachable case.
func TestMintErrorNamesOnlyFilesThatExist(t *testing.T) {
	now := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
	s, home := newMintServer(t, now, "goodcode", mintSuccessScreen("1 year", "sk-ant-zzz42-AAAABBBBCCCCDDDDEEEEFFFF"))

	blocked := filepath.Join(agent.ClaudeStagedSetupTokenDir(home), "capture-20261002T120000Z.screen.txt")
	if err := os.MkdirAll(blocked, 0o700); err != nil {
		t.Fatal(err)
	}

	if w := mintStart(t, s); w.Code != http.StatusOK {
		t.Fatalf("start returned %d, body=%s", w.Code, w.Body.String())
	}
	w := mintCode(t, s, "goodcode")
	body := w.Body.String()

	// The raw capture still happened, and is named.
	capture := filepath.Join(agent.ClaudeStagedSetupTokenDir(home), "capture-20261002T120000Z.pty")
	if _, err := os.Stat(capture); err != nil {
		t.Fatalf("the raw capture was not kept: %v", err)
	}
	if !strings.Contains(body, capture) {
		t.Errorf("the error does not name the capture: %s", body)
	}
	// The sidecar could not be written, so it must not be offered.
	if strings.Contains(body, ".screen.txt") {
		t.Errorf("the error names a readable copy that was never written: %s", body)
	}
}

// TestMintSaysSoWhenNothingCouldBeKept: when even the raw capture fails, the
// log must not say "the terminal output was kept" and the error must not offer
// a file. A record asserting the safety net caught something it did not is the
// exact failure shape that cost a credential on 2026-10-05.
func TestMintSaysSoWhenNothingCouldBeKept(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root: a read-only directory would not deny the write")
	}
	now := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
	s, home := newMintServer(t, now, "goodcode", mintSuccessScreen("1 year", testSetupToken))

	// A staging directory that exists but cannot be written to: the capture
	// fails outright, which is the only way into that branch.
	dir := agent.ClaudeStagedSetupTokenDir(home)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	logs := captureLogs(t)

	if w := mintStart(t, s); w.Code != http.StatusOK {
		t.Fatalf("start returned %d, body=%s", w.Code, w.Body.String())
	}
	w := mintCode(t, s, "goodcode")

	if w.Code == http.StatusOK {
		t.Fatalf("the mint reported success with no credential stored: %s", w.Body.String())
	}
	if strings.Contains(w.Body.String(), "was saved at") {
		t.Errorf("the error offers a capture that was never written: %s", w.Body.String())
	}
	out := logs.String()
	if !strings.Contains(out, "could not be kept") {
		t.Errorf("the log does not say the output was lost: %s", out)
	}
	if strings.Contains(out, "the terminal output was kept") {
		t.Errorf("the log claims the output was kept when it was not: %s", out)
	}
}

// mintSuccessScreenOutOfOrder writes the token the way the renderer really does
// on the screen that cost a credential: the cells are placed with cursor motion,
// so the bytes never spell the token out in order.
//
// This is a fixture no flat search can satisfy and the replay handles without
// noticing. It is NOT a transcript of the real failure: driving the real CLI
// (2.1.268) at 4000x200 shows only FORWARD cursor jumps, so the backwards jump
// here is a model, and the likelier real mechanism is repaint elision across
// frames. What it pins is the property that matters -- that a flat search over
// the stream cannot stand in for the render -- which is what the 2026-10-05
// capture proved when its sidecar rendered "sk-ant-oat01-G…" from a buffer the
// gate had just declared tokenless. A capture of a real success screen would be
// the better fixture; getting one costs a consent and a credential. If a future
// rotation ever produces one, keep it: internal/webui/testdata/ is where it
// belongs, with a .screen.txt oracle beside it like startup.bin and error.bin.
func mintSuccessScreenOutOfOrder(token string) string {
	// The split falls INSIDE the prefix: "sk-ant" is written last, and
	// everything from "-oat01…" onwards first. Flattened in stream order the
	// bytes read "-oat01…sk-ant", so the prefix appears nowhere — which is the
	// property the old pre-render gate could not survive.
	head := token[:6]
	tail := token[6:]
	return "\x1b[2GYour\x1b[7GOAuth\x1b[13Gtoken:\r\r\n" +
		// The tail is written FIRST, at the column it belongs in, then the
		// cursor jumps back to column 2 and the head is written.
		"\x1b[2G\x1b[" + strconv.Itoa(2+len(head)) + "G" + tail +
		"\x1b[2G" + head + "\r\r\n" +
		"\x1b[2GStore\x1b[8Gthis\x1b[13Gtoken\x1b[19Gsecurely.\r\r\n"
}

// TestMintReadsATokenWrittenOutOfOrder: the renderer positions cells with cursor
// motion, so the token can be complete on screen while appearing nowhere in the
// stream — in any flattening. The scrape used to pre-filter the stream for the
// prefix and refuse before rendering, which is exactly how a minted credential
// was discarded on 2026-10-05 while the capture's own sidecar showed it.
func TestMintReadsATokenWrittenOutOfOrder(t *testing.T) {
	raw := mintSuccessScreenOutOfOrder(testSetupToken)

	// The premise: no flat search over these bytes can find the token.
	if strings.Contains(raw, setupTokenPrefix) {
		t.Fatal("the fixture spells the prefix out in the stream; it no longer models the failure")
	}
	if strings.Contains(normalizePtyText(raw), setupTokenPrefix) {
		t.Fatal("the flattened stream contains the prefix; it no longer models the failure")
	}

	if got := scrapeMintedSetupToken(raw); got != testSetupToken {
		t.Errorf("scrape = %q, want the token the screen shows", got)
	}
	// And the cleanup must see it too, or a capture holding a live credential
	// survives removal — which is what happened to the 11:36 capture.
	if !holdsTokenInTerminalOutput(raw, testSetupToken) {
		t.Error("the cleanup predicate cannot see a token written out of order")
	}
}
