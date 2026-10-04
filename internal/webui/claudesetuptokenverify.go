package webui

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/guettli/agentloop/internal/agent"
)

// Proving a captured token actually works, before the fleet depends on it.
//
// Reading a credential off a terminal cannot be made certain by better parsing.
// A stream that stopped mid-token yields a token that is short by a few
// characters and still satisfies validateSetupTokenShape, and the renderer gives
// no signal that it did. Stored, that parks every loop on a credential which
// cannot authenticate -- while the real token is already unrecoverable, because
// the CLI prints it once.
//
// So the token is used before it is trusted: one real request, with this token
// and nothing else, that must come back with a value only the model could have
// produced. The failure is specific and free -- verified against the live API,
// an invalid token answers
//
//	Failed to authenticate. API Error: 401 OAuth access token is invalid.
//
// before any generation happens. A valid one costs a handful of tokens, once per
// mint or paste, which is the cheapest certainty available.

// verifyTimeout bounds one verification attempt. Generous: it covers a cold
// `npx` resolution of the CLI inside the container, not just the API call.
const verifyTimeout = 90 * time.Second

// verifyAttempts is how many times a verification may fail on something that
// looks transient before the token is called bad. A network blip must not
// condemn a credential the operator cannot mint again for free.
const verifyAttempts = 2

// errTokenRejected means the API refused the credential: the capture is wrong,
// or the token has been revoked. Distinguished from a verification that could
// not be completed, because only this one means "do not store it".
var errTokenRejected = errors.New("the API rejected this token")

// authFailureMarkers are what the CLI prints when the credential is refused.
// Captured from the real binary with an invalid token, which answers exactly
//
//	Failed to authenticate. API Error: 401 OAuth access token is invalid.
//
// Anchored, not bare: a lone "401" matches a node stack frame (…:401:12), a
// port, or a proxy body, and reading an INCONCLUSIVE run as a refusal skips the
// retry and sends a good credential to the staging dead end.
var authFailureMarkers = []string{
	"failed to authenticate",
	"oauth access token is invalid",
	"invalid bearer token",
	"api error: 401",
	"status 401",
	"401 unauthorized",
}

// verifySetupToken runs one real request as the given token and returns nil only
// when the model's answer proves the credential works.
//
// The environment is built from scratch rather than inherited: ANTHROPIC_API_KEY
// or ANTHROPIC_AUTH_TOKEN in the daemon's environment would authenticate the
// request on their own and the verification would pass for ANY token, which is
// worse than not verifying at all. HOME is a throwaway directory so the lapsed
// session in the real one cannot satisfy it either.
func verifySetupToken(ctx context.Context, bin, token string) error {
	nonce, err := verifyNonce()
	if err != nil {
		return fmt.Errorf("generate a verification nonce: %w", err)
	}
	home, err := os.MkdirTemp("", "agentloop-verify-")
	if err != nil {
		return fmt.Errorf("create a throwaway HOME for verification: %w", err)
	}
	defer func() { _ = os.RemoveAll(home) }()

	var lastErr error
	for attempt := 1; attempt <= verifyAttempts; attempt++ {
		out, err := runVerify(ctx, bin, token, home, nonce)
		if answered(out, nonce) {
			return nil
		}
		if rejected(out) {
			// Unambiguous: the credential was refused. Retrying cannot help and
			// would only spend more of the operator's time.
			return fmt.Errorf("%w: %s", errTokenRejected, firstAuthLine(out))
		}
		lastErr = fmt.Errorf("the verification request did not return the expected answer (attempt %d/%d): %w: %s",
			attempt, verifyAttempts, err, redact(lastLine(out)))
		slog.Warn("a setup-token verification attempt was inconclusive", "component", "webui", "subsystem", "claude-auth",
			"attempt", attempt, "detail", redact(lastLine(out)))
	}
	return lastErr
}

// runVerify asks for a value only the model can return. A positive proof rather
// than the absence of an error, because the CLI reports an auth failure on
// stdout as well as in its exit status, and an exit status alone says nothing
// about whether the credential was accepted.
func runVerify(ctx context.Context, bin, token, home, nonce string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, verifyTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, bin, "-p",
		"Reply with exactly this text and nothing else: "+nonce)
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + home,
		"CLAUDE_CODE_OAUTH_TOKEN=" + token,
	}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// promptPhrase is the instruction the nonce is wrapped in. A line carrying both
// it and the nonce is an echo of the request, not an answer to it.
//
// The nonce travels in argv, so anything that quotes the arguments -- a usage
// error, a debug transcript -- contains it, and a plain substring match would
// verify a token that does not work. Nothing is added to the PROMPT to make the
// distinction: an extra marker in front of "this text" made the instruction
// ambiguous, and a model that answered with the marker attached would then read
// as an echo -- a false negative on the one flow whose failure costs a
// credential.
const promptPhrase = "reply with exactly this text"

// answered reports whether some line is the model's answer rather than an echo
// of what it was asked. A line that IS the nonce is the answer; a line that
// merely contains it qualifies only if it is not quoting the instruction.
func answered(out, nonce string) bool {
	for _, line := range strings.Split(stripANSI(out), "\n") {
		t := strings.TrimSpace(line)
		if t == nonce {
			return true
		}
		if strings.Contains(t, nonce) && !strings.Contains(strings.ToLower(t), promptPhrase) {
			return true
		}
	}
	return false
}

func rejected(out string) bool {
	low := strings.ToLower(out)
	for _, marker := range authFailureMarkers {
		if strings.Contains(low, marker) {
			return true
		}
	}
	return false
}

// firstAuthLine is the line that said the credential was refused, so the
// operator sees the API's own words.
func firstAuthLine(out string) string {
	for _, line := range strings.Split(stripANSI(out), "\n") {
		if rejected(line) {
			return redact(strings.TrimSpace(line))
		}
	}
	return redact(lastLine(out))
}

func verifyNonce() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "agentloop-ok-" + hex.EncodeToString(b), nil
}

// clearStagedCopies removes every staged file holding a token that has just
// become the fleet's credential — the JSON record, a raw .pty capture, its
// rendered sidecar, a .tmp left by a crash. Advisory: the token is already
// stored, so a failure here is logged, not returned.
func clearStagedCopies(home, token, how string) {
	n, err := agent.RemoveStagedClaudeSetupTokensFor(home, token)
	if err != nil {
		slog.Warn("could not remove staged copies of a setup-token that is now live",
			"component", "webui", "subsystem", "claude-auth", "how", how, "reason", redact(err.Error()))
		return
	}
	if n == 0 {
		return
	}
	slog.Info("removed staged copies of a setup-token that is now live",
		"component", "webui", "subsystem", "claude-auth", "how", how, "removed", n)
}

// renderedScreen is the replay's view of a capture, for the human-readable
// sidecar written next to a refused one. Empty when the stream renders to
// nothing, which keeps a useless file off disk.
func renderedScreen(raw string) string {
	screen := newVTScreen(ptyCols, ptyRows)
	screen.write(raw)
	lines := screen.lines()
	if len(lines) == 0 {
		return ""
	}
	return strings.Join(lines, "\n") + "\n"
}
