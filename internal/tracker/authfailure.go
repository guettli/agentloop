package tracker

import (
	"errors"
	"fmt"
	"net/http"
	"time"
)

// A forge PAT that has expired or been revoked makes every authenticated REST
// call come back 401. That failure mode takes out all loops at once and used
// to surface only as a generic per-tick "loop tick failed" error (issue #973).
// The types here classify a 401 as an auth failure — distinct from a
// rate-limit (403/429, see ratelimit.go) or a read-only identity
// (ErrNoWriteAccess, see access.go) — so the loop can skip the tick with one
// clear line, feed the Web UI banner and notify the operator, instead of
// re-failing the whole tick 12×/hour.

// TokenExpiryHeader is the response header GitHub sets on any request
// authenticated with a PAT, carrying the token's expiry. Reading it lets the
// daemon warn "expires in N days" before the token breaks, without a dedicated
// endpoint. Fine-grained and classic PATs both set it; a non-expiring token
// omits it.
const TokenExpiryHeader = "github-authentication-token-expiration"

// ErrForgeAuth is the sentinel a forge token-authentication failure (HTTP 401)
// wraps, mirroring ErrNoWriteAccess. Callers detect it with errors.Is (or the
// richer IsAuthFailure, which also returns the token expiry) and skip the tick
// rather than treating it as a generic error.
var ErrForgeAuth = errors.New("forge token is invalid, revoked or expired")

// httpAuthError marks a forge response the caller should treat as a
// token-authentication failure (HTTP 401). It carries the token expiry when
// the response surfaced one — usually it does not, since the rejected request
// is unauthenticated, but a fine-grained PAT close to expiry can still report
// it on the borderline call.
type httpAuthError struct {
	statusCode int
	resource   string
	expiry     time.Time
}

func (e *httpAuthError) Error() string {
	return fmt.Sprintf("%v (%d) on %s; rotate the forge token", ErrForgeAuth, e.statusCode, e.resource)
}

// Unwrap lets errors.Is(err, ErrForgeAuth) match, so callers that only need the
// boolean classification (and tests) can build one with
// fmt.Errorf("%w", ErrForgeAuth) exactly as they do for ErrNoWriteAccess.
func (e *httpAuthError) Unwrap() error { return ErrForgeAuth }

// newHTTPAuthError builds an httpAuthError from a 401 forge response,
// capturing the token expiry header when present.
func newHTTPAuthError(resp *http.Response, resource string) error {
	e := &httpAuthError{statusCode: resp.StatusCode, resource: resource}
	if exp, ok := ParseTokenExpiry(resp.Header.Get(TokenExpiryHeader)); ok {
		e.expiry = exp
	}
	return e
}

// IsAuthFailure reports whether err is a forge token-authentication failure
// (a 401) and, when the response surfaced one, the token's expiry. The caller
// should treat an auth-failed operation as "skip this tick and surface the
// state" rather than a generic tick error: retrying the same doomed calls
// every interval just pins the log with 401s until the token is rotated.
func IsAuthFailure(err error) (bool, time.Time) {
	if err == nil {
		return false, time.Time{}
	}
	var hae *httpAuthError
	if errors.As(err, &hae) {
		return true, hae.expiry
	}
	// A sentinel-wrapped error (errors.Is) still classifies as an auth failure,
	// it just carries no expiry — this is the shape tests and any non-HTTP
	// caller build with fmt.Errorf("%w", ErrForgeAuth).
	if errors.Is(err, ErrForgeAuth) {
		return true, time.Time{}
	}
	return false, time.Time{}
}

// tokenExpiryLayouts are the timestamp shapes GitHub has used for the
// github-authentication-token-expiration header. The documented form is a
// space-separated "2006-01-02 15:04:05 MST"; the numeric-offset and RFC3339
// forms are accepted defensively so a format tweak does not silently drop the
// heads-up.
var tokenExpiryLayouts = []string{
	"2006-01-02 15:04:05 MST",
	"2006-01-02 15:04:05 -0700",
	time.RFC3339,
}

// ParseTokenExpiry parses the token-expiration header value, returning
// (zero, false) for an empty or unrecognised value.
func ParseTokenExpiry(v string) (time.Time, bool) {
	if v == "" {
		return time.Time{}, false
	}
	for _, layout := range tokenExpiryLayouts {
		if t, err := time.Parse(layout, v); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// noteTokenExpiryHeader refreshes the Client's cached forge-token expiry from a
// response's headers. Called as a side effect of the authenticated REST probes
// (access.go / conditional.go) so ForgeTokenExpiry can answer without an extra
// call. A header that is absent (non-expiring token, 401 with no header,
// non-GitHub backend) leaves the last-known value untouched.
func (c *Client) noteTokenExpiryHeader(h http.Header) {
	exp, ok := ParseTokenExpiry(h.Get(TokenExpiryHeader))
	if !ok {
		return
	}
	c.tokenExpMu.Lock()
	c.tokenExp = exp
	c.tokenExpOK = true
	c.tokenExpMu.Unlock()
}

// ForgeTokenExpiry returns the most recent forge-token expiry the Client
// observed on an authenticated response, and whether one has been seen. The
// loop preflight reads it after a successful write-access probe so the Web UI
// can render an "expires in N days" heads-up (issue #973).
func (c *Client) ForgeTokenExpiry() (time.Time, bool) {
	c.tokenExpMu.Lock()
	defer c.tokenExpMu.Unlock()
	return c.tokenExp, c.tokenExpOK
}
