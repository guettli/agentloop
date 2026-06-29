package tracker

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	gogithub "github.com/google/go-github/v82/github"
)

// RateLimitKind classifies a forge rate-limit hit. The Web UI surfaces it so
// an operator can tell a long primary-quota wait apart from a short
// secondary / anti-abuse cooldown (issue #511).
type RateLimitKind string

const (
	// RateLimitPrimary is GitHub's per-token hourly quota (X-RateLimit-Reset
	// in the response). On exhaustion it surfaces as a 403 with a typed
	// *RateLimitError from go-github.
	RateLimitPrimary RateLimitKind = "primary"
	// RateLimitSecondary is GitHub's anti-abuse / burst throttle, surfaced
	// as a 403 with a typed *AbuseRateLimitError carrying Retry-After.
	RateLimitSecondary RateLimitKind = "secondary"
	// RateLimitUnknown is the fallback for backends whose plain-text errors
	// do not let us distinguish primary from secondary (Gitea/Forgejo,
	// GitLab) — the Web UI still shows the cooldown but as kind "unknown".
	RateLimitUnknown RateLimitKind = "unknown"
)

// httpRateLimitError carries a forge response that callers should treat as a
// rate-limit hit. It is what the per-backend single-branch helpers raise when
// the forge returns 403 (rate exhausted) or 429 (too many requests) so the
// per-issue rate-limit catch in pollAutoMerge/pollCIGates can degrade the call
// to "wait next tick" without failing the whole tick.
type httpRateLimitError struct {
	statusCode int
	resource   string
	resetAt    time.Time
	kind       RateLimitKind
}

func (e *httpRateLimitError) Error() string {
	resetMsg := "rate reset unknown"
	if !e.resetAt.IsZero() {
		resetMsg = fmt.Sprintf("rate reset in %ds", int(time.Until(e.resetAt).Seconds()))
	}
	return fmt.Sprintf("forge rate-limited (%d) on %s [%s]", e.statusCode, e.resource, resetMsg)
}

// newHTTPRateLimitError builds an httpRateLimitError from a forge response,
// honouring X-RateLimit-Reset (epoch) and Retry-After (seconds) when present.
// A reset hint on X-RateLimit-Reset is classified as a primary 5k/h quota
// hit; a Retry-After-only response (the secondary anti-abuse signal) is
// classified accordingly so the UI can label it as such (issue #511).
func newHTTPRateLimitError(resp *http.Response, resource string) error {
	e := &httpRateLimitError{statusCode: resp.StatusCode, resource: resource, kind: RateLimitUnknown}
	if v := resp.Header.Get("X-RateLimit-Reset"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
			e.resetAt = time.Unix(n, 0)
			e.kind = RateLimitPrimary
			return e
		}
	}
	if v := resp.Header.Get("RateLimit-Reset"); v != "" {
		// GitLab-style (RFC 7240): seconds-until-reset.
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			e.resetAt = time.Now().Add(time.Duration(n) * time.Second)
			e.kind = RateLimitPrimary
			return e
		}
	}
	if v := resp.Header.Get("Retry-After"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			e.resetAt = time.Now().Add(time.Duration(n) * time.Second)
			e.kind = RateLimitSecondary
		}
	}
	return e
}

// IsRateLimit reports whether err is a forge rate-limit / abuse response and,
// when known, the time at which the limit resets. The caller should treat a
// rate-limited operation as "wait and try next tick" rather than a failure: the
// reset time is advisory (zero when the forge did not surface one).
//
// Detection covers:
//   - go-github's typed *RateLimitError (primary 403 with X-RateLimit-Reset).
//   - go-github's typed *AbuseRateLimitError (secondary 403 with Retry-After).
//   - Plain-text errors from Gitea/Forgejo/GitLab whose backends in the forge
//     library do not wrap responses in typed errors; we match on the canonical
//     "rate limit" / "too many requests" / "429" strings and parse a
//     "[rate reset in Ns]" hint when present.
//
// See IsRateLimitDetail for the same detection plus a Kind classification
// (primary/secondary/unknown) used by the Web UI banner (issue #511).
func IsRateLimit(err error) (bool, time.Time) {
	ok, at, _ := IsRateLimitDetail(err)
	return ok, at
}

// IsRateLimitDetail is IsRateLimit plus a Kind classification for the Web UI
// rate-limit indicator (issue #511): primary (5k/h quota), secondary
// (anti-abuse burst throttle) or unknown when the backend's error shape does
// not let us tell them apart.
func IsRateLimitDetail(err error) (bool, time.Time, RateLimitKind) {
	if err == nil {
		return false, time.Time{}, ""
	}
	var hrl *httpRateLimitError
	if errors.As(err, &hrl) {
		kind := hrl.kind
		if kind == "" {
			kind = RateLimitUnknown
		}
		return true, hrl.resetAt, kind
	}
	var rle *gogithub.RateLimitError
	if errors.As(err, &rle) {
		return true, rle.Rate.Reset.Time, RateLimitPrimary
	}
	var arle *gogithub.AbuseRateLimitError
	if errors.As(err, &arle) {
		if arle.RetryAfter != nil {
			return true, time.Now().Add(*arle.RetryAfter), RateLimitSecondary
		}
		return true, time.Time{}, RateLimitSecondary
	}
	msg := strings.ToLower(err.Error())
	if !isRateLimitMessage(msg) {
		return false, time.Time{}, ""
	}
	return true, parseResetIn(msg), RateLimitUnknown
}

func isRateLimitMessage(msg string) bool {
	switch {
	case strings.Contains(msg, "rate limit"):
		return true
	case strings.Contains(msg, "rate-limit"):
		return true
	case strings.Contains(msg, "ratelimited"):
		return true
	case strings.Contains(msg, "too many requests"):
		return true
	case strings.Contains(msg, " 429 "), strings.HasSuffix(msg, " 429"), strings.Contains(msg, "status 429"):
		return true
	}
	return false
}

var resetInRe = regexp.MustCompile(`rate reset in (\d+)\s*([smh])`)

// parseResetIn extracts the "[rate reset in Ns]" hint that go-github (and
// stringified clones in other forge backends) include in error messages.
// Returns the zero time when no hint is present.
func parseResetIn(msg string) time.Time {
	m := resetInRe.FindStringSubmatch(msg)
	if len(m) != 3 {
		return time.Time{}
	}
	n, err := strconv.Atoi(m[1])
	if err != nil {
		return time.Time{}
	}
	var d time.Duration
	switch m[2] {
	case "s":
		d = time.Duration(n) * time.Second
	case "m":
		d = time.Duration(n) * time.Minute
	case "h":
		d = time.Duration(n) * time.Hour
	default:
		return time.Time{}
	}
	return time.Now().Add(d)
}
