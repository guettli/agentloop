package webui

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// writeFakeClaude writes a stand-in `claude` binary: a shell script that mimics
// `setup-token` — it prints an authorize URL, waits for a pasted code on stdin,
// and on the expected code writes a credentials file with the given expiry and
// prints "Login successful". This lets the whole pty/scrape/submit/verify
// pipeline run against a real subprocess without touching Anthropic.
func writeFakeClaude(t *testing.T, home string, expiresAtMs int64, wantCode string) string {
	t.Helper()
	script := filepath.Join(t.TempDir(), "claude")
	body := fmt.Sprintf(`#!/bin/sh
echo "Welcome to Claude Code"
echo "Browser didn't open? Use the url below to sign in (c to copy)"
echo "https://claude.com/cai/oauth/authorize?code=true&client_id=abc&response_type=code&scope=user:inference&code_challenge=xyz&state=st"
printf "Paste code here if prompted > "
read code
if [ "$code" = %q ]; then
  cat > %q <<JSON
{"claudeAiOauth":{"accessToken":"tok","refreshToken":"ref","expiresAt":%d,"scopes":["user:inference"],"subscriptionType":"max"}}
JSON
  echo "Login successful"
  exit 0
fi
echo "OAuth error: invalid authorization code"
exit 1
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
	if contains(url, "\n") || contains(url, "\x1b") {
		t.Fatalf("authorize URL not clean: %q", url)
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
	_, err := c.SubmitCode("wrongcode")
	if err == nil {
		t.Fatal("expected error on wrong code")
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

func TestClaudeAuthStatusExpired(t *testing.T) {
	c, home := newTestClaudeAuth(t, 0, "x")
	past := time.Date(2026, 7, 6, 12, 0, 0, 0, time.UTC).UnixMilli() // now-24h
	creds := fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"t","refreshToken":"r","expiresAt":%d,"subscriptionType":"max"}}`, past)
	if err := os.WriteFile(filepath.Join(home, ".claude", ".credentials.json"), []byte(creds), 0o600); err != nil {
		t.Fatal(err)
	}
	st := c.Status()
	if !st.Connected || !st.Expired {
		t.Fatalf("expected connected & expired, got %+v", st)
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

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return len(sub) == 0
}
