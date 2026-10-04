package webui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeFakeVerifyClaude writes a stand-in `claude` for print mode.
//
// It answers the way the real binary does: with the expected token it echoes
// the nonce it was asked to echo; with anything else it prints the API's refusal
// and STILL EXITS 0, which is why the real code checks the output rather than
// the exit status. It also echoes the nonce when ANTHROPIC_API_KEY is set,
// standing in for the CLI authenticating by API key — which is how a
// verification could pass for a token that does not work at all.
//
// It records HOME and the token it saw, so a test can prove what the daemon
// passed down.
func writeFakeVerifyClaude(t *testing.T, wantToken string) (bin, seenPath string) {
	t.Helper()
	dir := t.TempDir()
	seen := filepath.Join(dir, "seen.txt")
	script := filepath.Join(dir, "claude")
	body := fmt.Sprintf(`#!/bin/sh
printf 'HOME=%%s\nTOKEN=%%s\nAPIKEY=%%s\n' "$HOME" "$CLAUDE_CODE_OAUTH_TOKEN" "$ANTHROPIC_API_KEY" >> %q
nonce=$(printf '%%s\n' "$*" | tr ' ' '\n' | grep '^agentloop-ok-' | head -1)
if [ -n "$ANTHROPIC_API_KEY" ]; then
  echo "$nonce"
  exit 0
fi
if [ "$CLAUDE_CODE_OAUTH_TOKEN" = %q ]; then
  echo "$nonce"
  exit 0
fi
echo "Failed to authenticate. API Error: 401 OAuth access token is invalid."
exit 0
`, seen, wantToken)
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return script, seen
}

// TestVerifySetupTokenAcceptsOnlyAWorkingToken: the verification must rest on a
// value only the model could return, not on the absence of an error — the CLI
// reports an auth failure on stdout and exits 0.
func TestVerifySetupTokenAcceptsOnlyAWorkingToken(t *testing.T) {
	bin, _ := writeFakeVerifyClaude(t, testSetupToken)

	if err := verifySetupToken(context.Background(), bin, testSetupToken); err != nil {
		t.Errorf("a working token did not verify: %v", err)
	}

	err := verifySetupToken(context.Background(), bin, testSetupToken[:len(testSetupToken)-3])
	if err == nil {
		t.Fatal("a token the API refuses verified anyway")
	}
	if !errors.Is(err, errTokenRejected) {
		t.Errorf("err = %v, want errTokenRejected so the caller knows not to retry", err)
	}
	if !strings.Contains(err.Error(), "401") {
		t.Errorf("the error does not carry the API's words: %v", err)
	}
}

// TestVerifySetupTokenIgnoresTheAmbientEnvironment is the test that makes the
// verification worth anything. ANTHROPIC_API_KEY in the daemon's environment
// would authenticate the request on its own, so the verification would pass for
// ANY token — worse than not verifying. The lapsed session in the real HOME
// could do the same.
func TestVerifySetupTokenIgnoresTheAmbientEnvironment(t *testing.T) {
	bin, seenPath := writeFakeVerifyClaude(t, testSetupToken)
	// Both of these would make the fake answer for a token that cannot work.
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-api-should-not-be-passed-down")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "should-not-be-passed-down")
	home := t.TempDir()
	t.Setenv("HOME", home)

	err := verifySetupToken(context.Background(), bin, "sk-ant-oat01-a-token-that-does-not-work-at-all")

	if err == nil {
		t.Fatal("verification passed using the ambient credentials rather than the token")
	}
	seen, readErr := os.ReadFile(seenPath)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if strings.Contains(string(seen), "APIKEY=sk-ant-api") {
		t.Errorf("ANTHROPIC_API_KEY was passed to the verification: %s", seen)
	}
	if strings.Contains(string(seen), "HOME="+home+"\n") {
		t.Errorf("the verification ran with the daemon's HOME, where a session could satisfy it: %s", seen)
	}
	if !strings.Contains(string(seen), "TOKEN=sk-ant-oat01-a-token-that-does-not-work-at-all") {
		t.Errorf("the token under test was not the credential offered: %s", seen)
	}
}

// TestVerifySetupTokenRetriesAnInconclusiveRun: a network blip must not condemn a
// credential the operator cannot mint again for free, while a refusal must fail
// at once rather than retrying a verdict that cannot change.
func TestVerifySetupTokenRetriesAnInconclusiveRun(t *testing.T) {
	dir := t.TempDir()
	count := filepath.Join(dir, "runs")
	script := filepath.Join(dir, "claude")
	// Silence, not a refusal: inconclusive.
	body := fmt.Sprintf(`#!/bin/sh
echo run >> %q
exit 1
`, count)
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}

	err := verifySetupToken(context.Background(), script, testSetupToken)

	if err == nil {
		t.Fatal("an inconclusive verification reported success")
	}
	if errors.Is(err, errTokenRejected) {
		t.Error("an inconclusive verification was reported as a refusal; the token would be discarded")
	}
	runs, readErr := os.ReadFile(count)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if got := strings.Count(string(runs), "run"); got != verifyAttempts {
		t.Errorf("made %d attempts, want %d", got, verifyAttempts)
	}
}

// TestVerifySetupTokenIgnoresAnEchoedPrompt: the nonce travels in the prompt, so
// any output that quotes the arguments — a usage message, a debug transcript —
// contains it. Accepting that would verify a token that does not work.
func TestVerifySetupTokenIgnoresAnEchoedPrompt(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "claude")
	// Echoes the whole command line, as a usage error would, and then fails.
	body := `#!/bin/sh
echo "error: unknown option"
echo "usage: claude -p $*"
exit 2
`
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}

	err := verifySetupToken(context.Background(), script, testSetupToken)

	if err == nil {
		t.Fatal("an echoed prompt was accepted as the model's answer")
	}
	if errors.Is(err, errTokenRejected) {
		t.Error("an echoed prompt was read as a refusal; a good token would be discarded")
	}
}

// TestVerifySetupTokenDoesNotReadAStackFrameAsARefusal: a bare "401" appears in
// node stack frames and port numbers. Reading an inconclusive run as a refusal
// skips the retry and sends a working credential to the staging dead end.
func TestVerifySetupTokenDoesNotReadAStackFrameAsARefusal(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "claude")
	body := `#!/bin/sh
echo "Error: connect ETIMEDOUT 10.0.0.1:4010"
echo "    at TCPConnectWrap.afterConnect [as oncomplete] (node:net:401:12)"
exit 1
`
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}

	err := verifySetupToken(context.Background(), script, testSetupToken)

	if err == nil {
		t.Fatal("a failed run verified")
	}
	if errors.Is(err, errTokenRejected) {
		t.Error("a stack frame containing 401 was read as the API refusing the token")
	}
	// The API's real wording still is a refusal.
	real := filepath.Join(t.TempDir(), "claude")
	if err := os.WriteFile(real, []byte("#!/bin/sh\necho 'Failed to authenticate. API Error: 401 OAuth access token is invalid.'\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := verifySetupToken(context.Background(), real, testSetupToken); !errors.Is(err, errTokenRejected) {
		t.Errorf("the API's own refusal was not recognised: %v", err)
	}
}

// TestVerifySetupTokenIgnoresAWrappedEcho: an echo that wraps puts the nonce on
// a line of its own, where a per-line check for the instruction cannot see it
// two lines above. Surviving an output format nobody has seen is the whole job
// of this check — the real binary does not echo at all.
func TestVerifySetupTokenIgnoresAWrappedEcho(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "claude")
	// The prompt, wrapped so the nonce lands alone on the last line.
	body := `#!/bin/sh
nonce=$(printf '%s\n' "$*" | tr ' ' '\n' | grep '^agentloop-ok-' | head -1)
echo "claude: error: unrecognized arguments"
echo "usage: claude -p Reply with exactly this text and nothing"
echo "else: $nonce"
exit 2
`
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}

	err := verifySetupToken(context.Background(), script, testSetupToken)

	if err == nil {
		t.Fatal("a wrapped echo of the prompt was accepted as the model's answer")
	}
	if errors.Is(err, errTokenRejected) {
		t.Error("a wrapped echo was read as a refusal; a good token would be discarded")
	}
}
