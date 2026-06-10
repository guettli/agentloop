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

// httpRateLimitError carries a forge response that callers should treat as a
// rate-limit hit. It is what the per-backend single-branch helpers raise when
// the forge returns 403 (rate exhausted) or 429 (too many requests) so the
// per-issue rate-limit catch in pollAutoMerge/pollCIGates can degrade the call
// to "wait next tick" without failing the whole tick.
type httpRateLimitError struct {
	statusCode int
	resource   string
	resetAt    time.Time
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
func newHTTPRateLimitError(resp *http.Response, resource string) error {
	e := &httpRateLimitError{statusCode: resp.StatusCode, resource: resource}
	if v := resp.Header.Get("X-RateLimit-Reset"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
			e.resetAt = time.Unix(n, 0)
			return e
		}
	}
	if v := resp.Header.Get("RateLimit-Reset"); v != "" {
		// GitLab-style (RFC 7240): seconds-until-reset.
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			e.resetAt = time.Now().Add(time.Duration(n) * time.Second)
			return e
		}
	}
	if v := resp.Header.Get("Retry-After"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			e.resetAt = time.Now().Add(time.Duration(n) * time.Second)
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
func IsRateLimit(err error) (bool, time.Time) {
	if err == nil {
		return false, time.Time{}
	}
	var hrl *httpRateLimitError
	if errors.As(err, &hrl) {
		return true, hrl.resetAt
	}
	var rle *gogithub.RateLimitError
	if errors.As(err, &rle) {
		return true, rle.Rate.Reset.Time
	}
	var arle *gogithub.AbuseRateLimitError
	if errors.As(err, &arle) {
		if arle.RetryAfter != nil {
			return true, time.Now().Add(*arle.RetryAfter)
		}
		return true, time.Time{}
	}
	msg := strings.ToLower(err.Error())
	if !isRateLimitMessage(msg) {
		return false, time.Time{}
	}
	return true, parseResetIn(msg)
}

func isRateLimitMessage(msg string) bool {
	switch {
	case strings.Contains(msg, "rate limit"):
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
