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
var authFailureMarkers = []string{
	"failed to authenticate",
	"oauth access token is invalid",
	"invalid bearer token",
	"401",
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
		if strings.Contains(out, nonce) {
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

// runVerify asks for a value only the model can return: an echo of a nonce. A
// positive proof, rather than the absence of an error, because the CLI reports
// an auth failure on stdout and still exits 0.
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
