package webui

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/guettli/agentloop/internal/agent"
)

// writeFakeClaude writes a stand-in `claude` binary: a shell script that mimics
// `setup-token` — it prints an authorize URL, waits for a pasted code on stdin,
// and on the expected code writes a credentials file with the given expiry and
// prints "Login successful". This lets the whole pty/scrape/submit/verify
// pipeline run against a real subprocess without touching Anthropic.
func writeFakeClaude(t *testing.T, home string, expiresAtMs int64, wantCode string) string {
	t.Helper()
	script := filepath.Join(t.TempDir(), "claude")
	// Mirrors the real `claude setup-token`: on a bad code it prints an error
	// banner and RE-PROMPTS (does not exit); on the right code it writes the
	// credentials file, prints success and lingers (the real binary shows a
	// success screen), so completion must be detected via the creds file rather
	// than process exit.
	body := fmt.Sprintf(`#!/bin/sh
echo "Welcome to Claude Code"
echo "Browser didn't open? Use the url below to sign in (c to copy)"
# The real binary prints the URL as an OSC-8 terminal hyperlink, whose
# parameter and visible text are the SAME url with only a BEL between them:
#   ESC ] 8 ; ; <url> BEL <url> ESC ] 8 ; ; BEL
# Reproduced verbatim (captured from claude-code 2.1.281 and 2.1.287) because a
# fixture that echoes a bare URL cannot tell a correct scrape from one that runs
# the two copies together — which is exactly the bug the plain echo hid.
url="https://claude.com/cai/oauth/authorize?code=true&client_id=abc&response_type=code&scope=user:inference&code_challenge=xyz&state=st"
printf '\033]8;;%%s\a%%s\033]8;;\a\n' "$url" "$url"
while true; do
  printf "Paste code here if prompted > "
  read code
  if [ "$code" = %q ]; then
    cat > %q <<JSON
{"claudeAiOauth":{"accessToken":"tok","refreshToken":"ref","expiresAt":%d,"scopes":["user:inference"],"subscriptionType":"max"}}
JSON
    echo "Login successful"
    sleep 30
    exit 0
  fi
  echo "OAuth error: Invalid code. Please make sure the full code was copied"
  echo "Press Enter to retry."
done
`, wantCode, filepath.Join(home, ".claude", ".credentials.json"), expiresAtMs)
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return script
}

func newTestClaudeAuth(t *testing.T, expiresAtMs int64, wantCode string) (*claudeAuth, string) {
	t.Helper()
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	// A .claude.json so the reported account is populated.
	if err := os.WriteFile(filepath.Join(home, ".claude.json"),
		[]byte(`{"oauthAccount":{"emailAddress":"dev@example.com"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 7, 7, 12, 0, 0, 0, time.UTC)
	c := &claudeAuth{
		binOverride: writeFakeClaude(t, home, expiresAtMs, wantCode),
		home:        home,
		// The production budget, deliberately: these tests assert the flow
		// resolves promptly on its own signals (a refreshed creds file, the
		// binary's error banner), so a short deadline here could mask a hang by
		// turning it into the same timeout error the fast paths never reach.
		codeTimeout: claudeAuthCodeTimeout,
		now:         func() time.Time { return now },
	}
	return c, home
}

func TestClaudeAuthReconnectHappyPath(t *testing.T) {
	future := time.Date(2026, 7, 7, 13, 0, 0, 0, time.UTC).UnixMilli() // now+1h
	c, _ := newTestClaudeAuth(t, future, "goodcode")

	// No credentials yet.
	if st := c.Status(); st.Connected {
		t.Fatalf("expected not-connected before reconnect, got %+v", st)
	}

	url, err := c.Start()
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if want := "oauth/authorize"; !contains(url, want) {
		t.Fatalf("authorize URL %q missing %q", url, want)
	}
	if contains(url, "\n") || contains(url, "\x1b") || contains(url, "\a") {
		t.Fatalf("authorize URL not clean: %q", url)
	}
	// Exactly one URL. The binary emits it twice inside an OSC-8 hyperlink, so a
	// scrape that does not stop at the BEL between the copies hands the operator
	// a link whose `state` parameter has a second whole URL glued onto it.
	if n := strings.Count(url, "https://"); n != 1 {
		t.Fatalf("authorize URL carries %d URLs, want 1: %q", n, url)
	}

	st, err := c.SubmitCode("goodcode")
	if err != nil {
		t.Fatalf("SubmitCode: %v", err)
	}
	if !st.Connected || st.Expired {
		t.Fatalf("expected connected & unexpired, got %+v", st)
	}
	if st.Account != "dev@example.com" {
		t.Fatalf("account = %q, want dev@example.com", st.Account)
	}
	if st.SubscriptionType != "max" {
		t.Fatalf("subscriptionType = %q, want max", st.SubscriptionType)
	}
	// Session is cleared after completion.
	if c.Status().InProgress {
		t.Fatal("session still in progress after completion")
	}
}

func TestClaudeAuthReconnectBadCode(t *testing.T) {
	future := time.Date(2026, 7, 7, 13, 0, 0, 0, time.UTC).UnixMilli()
	c, home := newTestClaudeAuth(t, future, "goodcode")

	if _, err := c.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	// A rejected code must fail fast (the binary re-prompts without exiting);
	// it must NOT block until claudeAuthCodeTimeout.
	t0 := time.Now()
	_, err := c.SubmitCode("wrongcode")
	if err == nil {
		t.Fatal("expected error on wrong code")
	}
	if elapsed := time.Since(t0); elapsed > 15*time.Second {
		t.Fatalf("SubmitCode hung on a bad code for %s (should fail fast on the error banner)", elapsed)
	}
	// Nothing should have been written.
	if _, statErr := os.Stat(filepath.Join(home, ".claude", ".credentials.json")); statErr == nil {
		t.Fatal("credentials file written despite rejected code")
	}
	if c.Status().InProgress {
		t.Fatal("failed session not cleared")
	}
}

func TestClaudeAuthSubmitWithoutStart(t *testing.T) {
	c, _ := newTestClaudeAuth(t, 0, "goodcode")
	if _, err := c.SubmitCode("x"); err == nil {
		t.Fatal("expected error submitting with no session")
	}
}

// TestClaudeAuthStatusExpired: a merely-lapsed accessToken that still has a
// refreshToken is NOT a reconnect-worthy state, even though the reconnect flow
// writes no refreshTokenExpiresAt. Claude Code renews the ~8h accessToken from
// the ~24d refresh session by itself, so showing the hard-error banner here
// demanded a human roughly every 8 hours (#1427) — the exact cadence #1415 set
// out to remove. Expired stays true only for a credential nothing can renew;
// see TestClaudeAuthStatusZeroExpiry for that case, which still reports true.
func TestClaudeAuthStatusExpired(t *testing.T) {
	c, home := newTestClaudeAuth(t, 0, "x")
	past := time.Date(2026, 7, 6, 12, 0, 0, 0, time.UTC).UnixMilli() // now-24h
	creds := fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"t","refreshToken":"r","expiresAt":%d,"subscriptionType":"max"}}`, past)
	if err := os.WriteFile(filepath.Join(home, ".claude", ".credentials.json"), []byte(creds), 0o600); err != nil {
		t.Fatal(err)
	}
	st := c.Status()
	if !st.Connected {
		t.Fatalf("expected connected, got %+v", st)
	}
	if st.Expired {
		t.Fatalf("a lapsed accessToken with a refreshToken is renewable, so it must NOT demand reconnect; got %+v", st)
	}
	// An already-expired token must NOT also be flagged as "expiring soon" —
	// the SPA renders the hard-error banner in that case and a redundant
	// warning banner would just be noise (issue #966).
	if st.ExpiringSoon {
		t.Errorf("expired token should not also be expiringSoon; got %+v", st)
	}
}

// TestClaudeAuthStatusZeroExpiry covers the 2026-08-25 auth incident: a
// credentials file whose token has expiresAt <= 0 is unusable (acpx's
// AuthCredentialsValid rejects it and every run fails with "OAuth session
// expired and could not be refreshed"), so Status must report Expired=true.
// Before the fix the `expiresAt > 0` guard skipped, leaving Expired=false while
// Connected stayed true, and needsReconnect() hid the banner on a dead fleet.
func TestClaudeAuthStatusZeroExpiry(t *testing.T) {
	for _, exp := range []int64{0, -1} {
		c, home := newTestClaudeAuth(t, 0, "x")
		creds := fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"t","refreshToken":"r","expiresAt":%d,"subscriptionType":"max"}}`, exp)
		if err := os.WriteFile(filepath.Join(home, ".claude", ".credentials.json"), []byte(creds), 0o600); err != nil {
			t.Fatal(err)
		}
		st := c.Status()
		if !st.Connected || !st.Expired {
			t.Fatalf("expiresAt=%d: expected connected & expired, got %+v", exp, st)
		}
		if st.ExpiringSoon {
			t.Errorf("expiresAt=%d: unusable token must not be expiringSoon; got %+v", exp, st)
		}
	}
}

// TestClaudeAuthStatusExpiringSoon is the issue #966 heads-up test.
//
// A token that is still valid but close to expiry should raise the
// ExpiringSoon flag so the SPA can render a soft-warning banner. A token
// with plenty of headroom must not raise it, or the banner would sit there
// forever and be ignored by the time re-auth actually matters.
func TestClaudeAuthStatusExpiringSoon(t *testing.T) {
	// newTestClaudeAuth freezes now() at 2026-07-07 12:00 UTC.
	now := time.Date(2026, 7, 7, 12, 0, 0, 0, time.UTC)
	// The heads-up banner tracks the *session* (refreshTokenExpiresAt), not the
	// ~8h accessToken which renews itself — so the fixture keeps the accessToken
	// healthy and varies only the session expiry (#1415).
	writeCreds := func(t *testing.T, home string, sessionExpiresAt time.Time) {
		t.Helper()
		body := fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"t","refreshToken":"r","expiresAt":%d,"refreshTokenExpiresAt":%d,"subscriptionType":"max"}}`,
			now.Add(time.Hour).UnixMilli(), sessionExpiresAt.UnixMilli())
		if err := os.WriteFile(filepath.Join(home, ".claude", ".credentials.json"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("inside the window flags expiringSoon with a day count", func(t *testing.T) {
		c, home := newTestClaudeAuth(t, 0, "x")
		writeCreds(t, home, now.Add(3*24*time.Hour+2*time.Hour)) // ~3 days out
		st := c.Status()
		if !st.Connected || st.Expired {
			t.Fatalf("expected connected & unexpired, got %+v", st)
		}
		if !st.ExpiringSoon {
			t.Errorf("token within window must set expiringSoon; got %+v", st)
		}
		if st.DaysUntilExpiry != 3 {
			t.Errorf("daysUntilExpiry = %d, want 3", st.DaysUntilExpiry)
		}
	})

	t.Run("outside the window stays quiet", func(t *testing.T) {
		c, home := newTestClaudeAuth(t, 0, "x")
		writeCreds(t, home, now.Add(30*24*time.Hour)) // 30 days out — well outside
		st := c.Status()
		if st.ExpiringSoon || st.DaysUntilExpiry != 0 {
			t.Errorf("healthy token must not raise expiringSoon; got %+v", st)
		}
	})

	t.Run("last-day rounds down to zero", func(t *testing.T) {
		c, home := newTestClaudeAuth(t, 0, "x")
		writeCreds(t, home, now.Add(6*time.Hour)) // <1 day, still valid
		st := c.Status()
		if !st.ExpiringSoon {
			t.Errorf("expected expiringSoon, got %+v", st)
		}
		if st.DaysUntilExpiry != 0 {
			t.Errorf("daysUntilExpiry = %d, want 0", st.DaysUntilExpiry)
		}
	})
}

// TestClaudeAuthStatusExpiredTracksTheSessionNotTheAccessToken is the regression
// guard for the operator-facing half of issue #1415. The SPA drives its red
// "Claude authentication expired — Reconnect Claude" banner off Expired
// (needsReconnect in claudeAuth.svelte.ts), so keying that on the ~8h accessToken
// made the UI demand an interactive re-auth every 8 hours even though the CLI
// could renew the token itself. Expired must instead mean "no live session left",
// staying false while the refreshToken can still renew and flipping true only
// once it cannot.
func TestClaudeAuthStatusExpiredTracksTheSessionNotTheAccessToken(t *testing.T) {
	// newTestClaudeAuth freezes now() at 2026-07-07 12:00 UTC.
	now := time.Date(2026, 7, 7, 12, 0, 0, 0, time.UTC)
	write := func(t *testing.T, home string, oauth string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(home, ".claude", ".credentials.json"),
			[]byte(`{"claudeAiOauth":{`+oauth+`,"subscriptionType":"max"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name        string
		oauth       string
		wantExpired bool
	}{
		{
			name:        "lapsed accessToken with a live refreshToken is not expired",
			oauth:       fmt.Sprintf(`"accessToken":"t","refreshToken":"r","expiresAt":%d,"refreshTokenExpiresAt":%d`, now.Add(-2*time.Hour).UnixMilli(), now.Add(20*24*time.Hour).UnixMilli()),
			wantExpired: false,
		},
		{
			name:        "lapsed accessToken and lapsed refreshToken is expired",
			oauth:       fmt.Sprintf(`"accessToken":"t","refreshToken":"r","expiresAt":%d,"refreshTokenExpiresAt":%d`, now.Add(-30*24*time.Hour).UnixMilli(), now.Add(-2*time.Hour).UnixMilli()),
			wantExpired: true,
		},
		{
			name:        "lapsed accessToken with no refreshToken is expired",
			oauth:       fmt.Sprintf(`"accessToken":"t","refreshToken":"","expiresAt":%d`, now.Add(-2*time.Hour).UnixMilli()),
			wantExpired: true,
		},
		{
			// The 2026-08-25 incident state: must stay expired so the banner fires.
			name:        "expiresAt<=0 with nothing to renew from is expired",
			oauth:       `"accessToken":"","refreshToken":"","expiresAt":0`,
			wantExpired: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, home := newTestClaudeAuth(t, 0, "x")
			write(t, home, tc.oauth)
			st := c.Status()
			if !st.Connected {
				t.Fatalf("a readable credential must report connected, got %+v", st)
			}
			if st.Expired != tc.wantExpired {
				t.Errorf("Expired = %v, want %v (got %+v)", st.Expired, tc.wantExpired, st)
			}
		})
	}
}

func TestResolveBinOverrideMissing(t *testing.T) {
	c := &claudeAuth{binOverride: "/nonexistent/claude", home: t.TempDir(), now: time.Now}
	if _, err := c.resolveBin(); err == nil {
		t.Fatal("expected error for missing override binary")
	}
}

func TestResolveBinFromNpxCache(t *testing.T) {
	home := t.TempDir()
	binDir := filepath.Join(home, ".npm", "_npx", "deadbeef", "node_modules", "@anthropic-ai", "claude-code", "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(binDir, "claude.exe")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	c := &claudeAuth{home: home, now: time.Now}
	// PATH lookup must miss so the cache scan is exercised.
	t.Setenv("PATH", filepath.Join(home, "empty-bin"))
	got, err := c.resolveBin()
	if err != nil {
		t.Fatalf("resolveBin: %v", err)
	}
	if got != bin {
		t.Fatalf("resolveBin = %q, want %q", got, bin)
	}
}

// TestAuthorizeURLScrapeStopsAtTheOSC8BEL pins the scrape against the bytes the
// real binary emits.
//
// Both flows print the authorize URL as an OSC-8 terminal hyperlink, and the
// hyperlink's parameter and its visible text are the same URL with a single BEL
// between them. The previous character class stopped only at whitespace, ESC and
// quotes, so it matched straight through that BEL and returned both copies joined
// — the second URL ending up inside the first one's `state` parameter. The flow
// then handed that to the SPA as the link for the operator to click.
//
// The two inputs below are verbatim captures of the raw pty output, `auth login
// --claudeai` on claude-code 2.1.281 (the worker image's version) and
// `setup-token` on 2.1.287; the latter carries an `id=` parameter on the OSC-8
// introducer where the former has none, so both introducer forms are covered.
func TestAuthorizeURLScrapeStopsAtTheOSC8BEL(t *testing.T) {
	const loginURL = "https://claude.com/cai/oauth/authorize?code=true&client_id=9d1c250a-e61b-44d9-88ed-5944d1962f5e" +
		"&response_type=code&redirect_uri=https%3A%2F%2Fplatform.claude.com%2Foauth%2Fcode%2Fcallback" +
		"&scope=org%3Acreate_api_key+user%3Aprofile+user%3Ainference+user%3Asessions%3Aclaude_code" +
		"+user%3Amcp_servers+user%3Afile_upload+user%3Aplugins" +
		"&code_challenge=WgwB8UUa8noBTqpr8kUL5o0Li64zrUVdKYcjIgIC578&code_challenge_method=S256" +
		"&state=JNJrJbjL52uEdhRk45gO4YXAdd15iXf9x4HB2vXX02A"
	const mintURL = "https://claude.com/cai/oauth/authorize?code=true&client_id=9d1c250a-e61b-44d9-88ed-5944d1962f5e" +
		"&response_type=code&redirect_uri=https%3A%2F%2Fplatform.claude.com%2Foauth%2Fcode%2Fcallback" +
		"&scope=user%3Ainference" +
		"&code_challenge=zmgu6MCKz50zugYEfawcw1PA67_Hb_yHFyovuTbmFG4&code_challenge_method=S256" +
		"&state=5S_UqPG2WbIZvop9OVv6V4Oc6KJo9773301UOtV4oZ0"

	for _, tc := range []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "auth login hyperlink without an id parameter",
			raw:  "below\x1b[35Gto\x1b[44Gsign\r\r\n\x1b]8;;" + loginURL + "\a" + loginURL + "\x1b]8;;\a\r\r\n",
			want: loginURL,
		},
		{
			name: "setup-token hyperlink with an id parameter",
			raw:  "copy)\r\r\n\r\r\n\x1b]8;id=1hy9w6b;" + mintURL + "\a" + mintURL + "\x1b]8;;\a\r\r\n",
			want: mintURL,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := string(authorizeURLRE.Find([]byte(tc.raw)))
			if got != tc.want {
				t.Fatalf("scraped URL\n got %q\nwant %q", got, tc.want)
			}
		})
	}
}

func TestStripANSIAndLastLine(t *testing.T) {
	in := "line one\r\n\x1b[32mLogin successful\x1b[0m\n"
	if got := lastLine(in); got != "Login successful" {
		t.Fatalf("lastLine = %q", got)
	}
}

func TestParseClaudeCreds(t *testing.T) {
	if parseClaudeCreds([]byte("not json")) != nil {
		t.Fatal("expected nil for malformed json")
	}
	if parseClaudeCreds([]byte(`{"other":1}`)) != nil {
		t.Fatal("expected nil when claudeAiOauth absent")
	}
	c := parseClaudeCreds([]byte(`{"claudeAiOauth":{"expiresAt":123,"subscriptionType":"pro"}}`))
	if c == nil || c.ExpiresAt != 123 || c.SubscriptionType != "pro" {
		t.Fatalf("parseClaudeCreds = %+v", c)
	}
}

func TestDetectAuthError(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{"Welcome to Claude Code\nPaste code here > ", false},
		{"\x1b[31mOAuth error: Invalid code. Please make sure the full code was copied\x1b[0m\nPress Enter to retry.", true},
		{"Some noise\nauthentication failed\n", true},
		{"Login successful\nToken expires 2027-01-01", false}, // "expire" must not trip it
	}
	for _, tc := range cases {
		got := detectAuthError(tc.in) != ""
		if got != tc.want {
			t.Errorf("detectAuthError(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestRedact(t *testing.T) {
	in := "token sk-ant-oat01-AbCdEf123-456_xyz and a plain word"
	got := redact(in)
	if contains(got, "sk-ant-oat01") {
		t.Fatalf("token not redacted: %q", got)
	}
	if !contains(got, "plain word") {
		t.Fatalf("over-redacted: %q", got)
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return len(sub) == 0
}

// TestClaudeAuthStatusReportsAuthHold is the issue #794 regression test.
//
// The credentials file is the only thing the status endpoint used to look at,
// so a revoked-but-unexpired token reported connected=true, expired=false and
// the SPA's needsReconnect() stayed false: the operator saw "Claude
// subscription needs re-authentication" comments on the issue but got no
// reconnect banner or link in the Web UI. The parked loops are the honest
// signal, so the endpoint must fold them in.
func TestClaudeAuthStatusReportsAuthHold(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	s := newSummaryTestServer(t, now)

	// A token that looks perfectly healthy on disk: present, unexpired.
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o700); err != nil {
		t.Fatal(err)
	}
	creds := fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"revoked","expiresAt":%d}}`,
		now.Add(3*time.Hour).UnixMilli())
	if err := os.WriteFile(filepath.Join(home, ".claude", ".credentials.json"), []byte(creds), 0o644); err != nil {
		t.Fatal(err)
	}
	s.claudeAuth.home = home
	s.claudeAuth.now = func() time.Time { return now }

	// Baseline: no loop is parked, so no reconnect is being asked for.
	var st claudeAuthStatus
	w := authedAPI(t, s, "GET", "/api/v1/claude-auth", "")
	if w.Code != 200 {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	decode(t, w, &st)
	if !st.Connected || st.Expired {
		t.Fatalf("fixture should look healthy on disk; got %+v", st)
	}
	if st.AuthHold {
		t.Errorf("no loop is parked, so authHold must be false; got %+v", st)
	}

	// Now the loop parks on an auth hold: real runs are failing to authenticate
	// against that same unexpired token. The hold is fingerprinted against the
	// token on disk (as setAuthCooldown does) and carries the run's real error.
	detail := "authentication_failed: OAuth session expired and could not be refreshed"
	writeAuthCooldown(t, s.cfg.Data.DataDir, "demo", now.Add(2*time.Hour),
		agent.CredentialsFingerprint(home), detail)

	w = authedAPI(t, s, "GET", "/api/v1/claude-auth", "")
	if w.Code != 200 {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	st = claudeAuthStatus{}
	decode(t, w, &st)
	if !st.AuthHold {
		t.Fatal("a parked auth-hold loop must set authHold — otherwise the SPA shows no reconnect banner (#794)")
	}
	if len(st.AuthHoldLoops) != 1 || st.AuthHoldLoops[0] != "demo" {
		t.Errorf("authHoldLoops = %v, want [demo]", st.AuthHoldLoops)
	}
	// The banner must quote the run's actual failure, not diagnose one (#1163).
	if st.AuthHoldError != detail {
		t.Errorf("authHoldError = %q, want the persisted run failure %q", st.AuthHoldError, detail)
	}
	// The disk-derived fields must keep telling the truth: the token really is
	// present and unexpired. It is simply not accepted.
	if !st.Connected || st.Expired {
		t.Errorf("authHold must not fake expiry; got %+v", st)
	}

	// A genuine reconnect replaces the token on disk. The banner must clear on
	// the very next poll — not linger until the parked loop happens to tick and
	// delete cooldown.json (issue #1163). The cooldown file is deliberately left
	// in place: the Web UI reader must apply the same released-check the loop
	// package does rather than wait for the on-disk clear.
	fresh := fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"reconnected","expiresAt":%d}}`,
		now.Add(30*24*time.Hour).UnixMilli())
	if err := os.WriteFile(filepath.Join(home, ".claude", ".credentials.json"), []byte(fresh), 0o644); err != nil {
		t.Fatal(err)
	}
	w = authedAPI(t, s, "GET", "/api/v1/claude-auth", "")
	if w.Code != 200 {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	st = claudeAuthStatus{}
	decode(t, w, &st)
	if st.AuthHold || len(st.AuthHoldLoops) > 0 {
		t.Errorf("a reconnect that changed the on-disk token must release the banner at once; got %+v", st)
	}
	if st.AuthHoldError != "" {
		t.Errorf("released hold must not keep quoting the stale failure; got %q", st.AuthHoldError)
	}
}

// writeAuthCooldown writes a cooldown.json with reason=auth, the shape the loop
// runner persists when it parks on a Claude re-auth failure. creds is the token
// fingerprint the hold was armed against (setAuthCooldown records the on-disk
// token's fingerprint, so a realistic fixture must match it or the release rule
// reads the hold as already resolved); detail is the sanitized failure the run
// reported.
func writeAuthCooldown(t *testing.T, dataDir, loopName string, until time.Time, creds, detail string) {
	t.Helper()
	dir := filepath.Join(dataDir, loopName)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"until":%q,"reason":"auth","creds":%q,"detail":%q}`,
		until.UTC().Format(time.RFC3339), creds, detail)
	if err := os.WriteFile(filepath.Join(dir, "cooldown.json"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestPtyTailIsReadableAndRedacted covers the four properties the failure logs
// depend on: the tail reads oldest-first (so it looks like a terminal), carries
// no escape bytes (a log record is not a terminal), never carries the credential
// the buffer may hold, and is bounded.
func TestPtyTailIsReadableAndRedacted(t *testing.T) {
	const token = "sk-ant-oat01-AAAABBBBCCCCDDDDEEEEFFFFGGGGHHHH_iiii-jjjj"
	raw := "first line\n" +
		"\x1b[38;5;246mcoloured\x1b[39m prompt\n" +
		"\n" +
		"Paste code here if prompted > \n" +
		"OAuth error: Invalid code\n" +
		token + "\n"

	tail := ptyTail(raw, "")

	if strings.Contains(tail, "\x1b") || strings.Contains(tail, "\x1b[") {
		t.Errorf("the tail carries escape bytes: %q", tail)
	}
	if strings.Contains(tail, token) || strings.Contains(tail, token[:24]) {
		t.Errorf("the tail carries the token: %q", tail)
	}
	if !strings.Contains(tail, "[redacted]") {
		t.Errorf("the token was not redacted: %q", tail)
	}
	if !strings.Contains(tail, "coloured prompt") {
		t.Errorf("colour codes were not stripped from the text: %q", tail)
	}
	// Oldest first: the error must read after the prompt that provoked it.
	prompt := strings.Index(tail, "Paste code here")
	oauthErr := strings.Index(tail, "OAuth error")
	if prompt < 0 || oauthErr < 0 || prompt > oauthErr {
		t.Errorf("the tail is not in terminal order: %q", tail)
	}
	if strings.Contains(tail, " |  | ") {
		t.Errorf("blank lines were kept: %q", tail)
	}
}

// TestPtyTailIsBounded: a flow that scrolled a wall of output must still log one
// readable record — bounded by lines and by runes, cut without splitting a
// multi-byte character.
func TestPtyTailIsBounded(t *testing.T) {
	// Long enough that eight of these lines exceed the rune cap -- otherwise the
	// truncation branch never runs and the assertions below pass vacuously.
	var sb strings.Builder
	for i := range 40 {
		fmt.Fprintf(&sb, "line %d: %s END%d\n", i, strings.Repeat("ü", 300), i)
	}

	tail := ptyTail(sb.String(), "")

	if n := strings.Count(tail, " | ") + 1; n > ptyTailLines {
		t.Errorf("kept %d lines, want at most %d", n, ptyTailLines)
	}
	if n := len([]rune(tail)); n != ptyTailMaxRunes {
		t.Fatalf("tail is %d runes, want exactly the cap %d -- the cut did not fire", n, ptyTailMaxRunes)
	}
	if !utf8.ValidString(tail) {
		t.Errorf("the rune cap split a character: %q", tail)
	}
	// The newest output is what explains a failure, so that is the end that
	// survives the cut -- and the oldest is what goes.
	if !strings.Contains(tail, "END39") {
		t.Errorf("the newest line was cut: %q", tail)
	}
	if strings.Contains(tail, "END30") {
		t.Errorf("the cut kept the oldest end instead of the newest: %q", tail)
	}
}

// TestPtyTailHidesTheSubmittedCode: the pty echoes the authorization code back
// into the buffer, and secretRE cannot match it -- "#" is outside its alphabet,
// so each half is matched alone and a half under 40 characters survives. Both
// the known value and the pattern must hide it (#1449).
func TestPtyTailHidesTheSubmittedCode(t *testing.T) {
	const code = "3f8e9b2a-1c4d-4e5f-8a9b-0c1d2e3f4a5b#st"

	// Proof the scrubbing is load-bearing rather than shadowed by redact(): the
	// generic redaction leaves this value completely untouched.
	if redact(code) != code {
		t.Fatalf("secretRE now redacts %q on its own — this test no longer proves anything", code)
	}

	// The shape the real flow produces: the prompt, then the echo of the code.
	tail := ptyTail("Paste code here if prompted > "+code+"\n", code)

	for _, leak := range []string{code, "3f8e9b2a-1c4d-4e5f-8a9b-0c1d2e3f4a5b", "0c1d2e3f4a5b"} {
		if strings.Contains(tail, leak) {
			t.Errorf("the tail carries the code (%q): %q", leak, tail)
		}
	}
	if !strings.Contains(tail, "Paste code here") {
		t.Errorf("scrubbing ate the diagnostic text: %q", tail)
	}

	// And with no code to scrub by value, the pattern alone must still catch an
	// echo -- a flow can fail before the caller knows what was submitted.
	if blind := ptyTail("> ac_0123456789abcdef#AbCdEf0123456789\n", ""); strings.Contains(blind, "ac_0123456789abcdef") {
		t.Errorf("the pattern missed an unscrubbed echo: %q", blind)
	}
}

// TestPtyTailHidesAWrappedToken: a token the pty wrapped across two lines used
// to leak its tail -- secretRE cannot match across the newline, so it redacted
// only the first half (#1449 review).
func TestPtyTailHidesAWrappedToken(t *testing.T) {
	const token = "sk-ant-oat01-AAAABBBBCCCCDDDDEEEEFFFFGGGGHHHH_iiii-jjjj"

	tail := ptyTail(token[:30]+"\n"+token[30:]+"\n", "")

	if strings.Contains(tail, token[30:]) {
		t.Errorf("the wrapped half of the token leaked: %q", tail)
	}
	if strings.Contains(tail, token[:24]) {
		t.Errorf("the first half of the token leaked: %q", tail)
	}
}

// captureLogs sends the default logger to a buffer for the rest of the test.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

// recordingWriter keeps every Write as its own entry, with the time it arrived:
// what submitCodeToPty must NOT do is put the code and the Enter in one write,
// or send them back to back.
type recordingWriter struct {
	writes []string
	at     []time.Time
	calls  int
	// err is returned on the call whose index (0-based) is failAt. Counted on
	// calls, not on recorded writes, so the failure happens exactly once -- a
	// sticky failure would make "stopped after the error" unfalsifiable.
	err    error
	failAt int
	short  bool
}

func (w *recordingWriter) Write(p []byte) (int, error) {
	defer func() { w.calls++ }()
	if w.err != nil && w.calls == w.failAt {
		return 0, w.err
	}
	if w.short {
		return len(p) - 1, nil
	}
	w.writes = append(w.writes, string(p))
	w.at = append(w.at, time.Now())
	return len(p), nil
}

// TestSubmitCodeToPtySendsTheEnterSeparately is the regression test for #1449's
// real cause. The CLI's raw-mode prompt swallows a chunk that ends in the CR:
// the code renders as asterisks but never submits, and the flow hangs to the
// deadline printing nothing. Measured against the real binary: one chunk 0/7,
// code then CR after a pause 7/7, code then CR immediately 0/1 -- so both the
// separate write AND the pause are load-bearing.
func TestSubmitCodeToPtySendsTheEnterSeparately(t *testing.T) {
	w := &recordingWriter{}

	if err := submitCodeToPty(w, "ac_abc#state"); err != nil {
		t.Fatalf("submitCodeToPty: %v", err)
	}

	if len(w.writes) != 2 {
		t.Fatalf("made %d writes (%q), want 2: the code, then the Enter", len(w.writes), w.writes)
	}
	if w.writes[0] != "ac_abc#state" {
		t.Errorf("first write = %q, want the code alone", w.writes[0])
	}
	if w.writes[1] != "\r" {
		t.Errorf("second write = %q, want the Enter alone", w.writes[1])
	}
	// The pause is the other half of the fix, so assert it happened. Expressed
	// against the constant rather than a magic number, so lowering the constant
	// cannot quietly make this pass unmeasured; half of it leaves enough slack
	// that a loaded machine cannot fail it, while removing the sleep does.
	if gap := w.at[1].Sub(w.at[0]); gap < codeEnterDelay/2 {
		t.Errorf("the Enter followed the code after %s, want a pause near %s", gap, codeEnterDelay)
	}
}

// TestSubmitCodeToPtyReportsAWriteFailure: a pty that has gone away must
// surface, not be followed by an Enter into nothing.
func TestSubmitCodeToPtyReportsAWriteFailure(t *testing.T) {
	w := &recordingWriter{err: errors.New("pty is closed"), failAt: 0}

	err := submitCodeToPty(w, "ac_abc#state")

	if err == nil {
		t.Fatal("a failed write was not reported")
	}
	if w.calls != 1 {
		t.Errorf("made %d write calls after the failure, want 1", w.calls)
	}
}

// TestSubmitCodeToPtyRejectsAShortWrite: half a code is not a code, and
// io.Writer is allowed to report a short write with no error at all.
func TestSubmitCodeToPtyRejectsAShortWrite(t *testing.T) {
	w := &recordingWriter{short: true}

	err := submitCodeToPty(w, "ac_abc#state")

	if !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("err = %v, want io.ErrShortWrite", err)
	}
}

// TestScrubCodeHidesTheFragmentTheMaskedFieldReveals: the CLI's field is masked
// but renders the last characters it received, so the buffer holds a short
// SUFFIX of the code rather than the code -- measured at 6 characters, which an
// earlier 6-character floor let through into a log record (#1449 review).
func TestScrubCodeHidesTheFragmentTheMaskedFieldReveals(t *testing.T) {
	const code = "Zm9vYmFyYmF6cXV1eA#c3RhdGV2YWx1ZXh5eg"
	half := "c3RhdGV2YWx1ZXh5eg"

	// What the real pty actually holds: asterisks, then the tail of the state.
	out := scrubCode("Paste code here if prompted > "+strings.Repeat("*", 31)+half[len(half)-6:], code)

	if strings.Contains(out, half[len(half)-6:]) {
		t.Errorf("the revealed fragment survived: %q", out)
	}
	if !strings.Contains(out, "Paste code here") {
		t.Errorf("scrubbing ate the diagnostic text: %q", out)
	}
	// A fragment below the floor is left alone: the tail stays readable.
	if got := scrubCode("ends with abc", "abcdefgh#ijklmnop"); got != "ends with abc" {
		t.Errorf("a 3-character fragment was scrubbed: %q", got)
	}
}

// TestStripANSIRemovesTheTerminalRestoreBurst: #1449's own error message reached
// the operator as "(B[>4m[<u78[>4m[<u" — the restore burst with only its ESC
// bytes removed, because ansiRE matched neither private-parameter CSI nor the
// two-byte ESC forms. Every sequence the renderer emits must be matched whole,
// or its tail survives into error details and log tails.
func TestStripANSIRemovesTheTerminalRestoreBurst(t *testing.T) {
	// Captured shapes: charset designator, modifyOtherKeys, keyboard-flag pop,
	// save/restore cursor, XTVERSION, bracketed paste, a colour.
	burst := "\x1b(B\x1b[>4m\x1b[<u\x1b7\x1b8\x1b[>0q\x1b[>4;2m\x1b[?2004h\x1b[38;5;246m"

	if got := stripANSI("done" + burst); got != "done" {
		t.Errorf("stripANSI left %q, want %q", got, "done")
	}
	// ESC # takes a digit (ESC # 8 is DECALN). Eating the "#" alone would leave
	// the digit behind, and a digit is token alphabet — the one place a leftover
	// byte could extend a credential rather than merely look untidy.
	if got := stripANSI("a\x1b#8b"); got != "ab" {
		t.Errorf("stripANSI of ESC#8 = %q, want %q", got, "ab")
	}
	// lastLine and ptyTail both read through stripANSI, so what an operator is
	// shown must be the CLI's words.
	if got := lastLine("OAuth error: Invalid code\r\n" + burst); got != "OAuth error: Invalid code" {
		t.Errorf("lastLine = %q", got)
	}
}

// TestAnsiSeqPatternRejectsIncompleteSequences is the guard on the grammar that
// mintedSetupTokenRE borrows for its terminator.
//
// A token is accepted as complete when a whole escape sequence follows it, so an
// alternative satisfiable by an INCOMPLETE sequence hands a split pty read a
// fabricated terminator — and a 20+ character truncation passes
// validateSetupTokenShape, so it would be stored as the fleet's credential. Any
// new alternative must keep this true (#1456).
func TestAnsiSeqPatternRejectsIncompleteSequences(t *testing.T) {
	whole := regexp.MustCompile(`^(?:` + ansiSeqPattern + `)$`)

	for _, partial := range []string{
		"\x1b", "\x1b[", "\x1b[3", "\x1b[39", "\x1b[>", "\x1b[>4",
		"\x1b]", "\x1b]8", "\x1b]8;;", "\x1b(", "\x1b#", "\x1bP", "\x1b_",
	} {
		if whole.MatchString(partial) {
			t.Errorf("%q matches as a complete sequence; a split read would fabricate a terminator", partial)
		}
	}
	// And the complete forms the real binary emits must still match, or a
	// genuine capture is lost.
	for _, complete := range []string{
		"\x1b[39m", "\x1b[38;5;246m", "\x1b[2G", "\x1b[1B", "\x1b[>4;2m", "\x1b[<u",
		"\x1b[?2004h", "\x1b(B", "\x1b7", "\x1b8", "\x1b#8", "\x1b]8;;\x07",
	} {
		if !whole.MatchString(complete) {
			t.Errorf("%q does not match; the renderer emits it", complete)
		}
	}
}
