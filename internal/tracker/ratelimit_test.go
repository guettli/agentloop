package tracker

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	gogithub "github.com/google/go-github/v82/github"
)

func TestIsRateLimitNilAndPlain(t *testing.T) {
	if ok, _, _ := IsRateLimitDetail(nil); ok {
		t.Fatal("nil error should not be classified as rate-limited")
	}
	if ok, _, _ := IsRateLimitDetail(errors.New("boom: 500 internal server error")); ok {
		t.Fatal("unrelated error should not be classified as rate-limited")
	}
}

func TestIsRateLimitGoGitHubTypedError(t *testing.T) {
	reset := time.Now().Add(27 * time.Second).Round(time.Second)
	req, err := http.NewRequest(http.MethodGet, "https://api.github.com/repos/o/r/branches", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	rle := &gogithub.RateLimitError{
		Rate:    gogithub.Rate{Limit: 5000, Remaining: 0, Reset: gogithub.Timestamp{Time: reset}},
		Message: "API rate limit exceeded for user ID 1",
		Response: &http.Response{
			Request:    req,
			StatusCode: http.StatusForbidden,
		},
	}
	// Wrap to make sure errors.As is used (not direct comparison).
	wrapped := fmt.Errorf("list branches: %w", rle)
	ok, at, _ := IsRateLimitDetail(wrapped)
	if !ok {
		t.Fatalf("expected rate-limited; err = %v", wrapped)
	}
	if !at.Equal(reset) {
		t.Errorf("reset time = %v, want %v", at, reset)
	}
}

func TestIsRateLimitGoGitHubAbuseError(t *testing.T) {
	d := 30 * time.Second
	u, _ := url.Parse("https://api.github.com/repos/o/r/issues")
	arle := &gogithub.AbuseRateLimitError{
		Message:    "You have exceeded a secondary rate limit",
		RetryAfter: &d,
		Response: &http.Response{
			Request:    &http.Request{Method: http.MethodGet, URL: u},
			StatusCode: http.StatusForbidden,
		},
	}
	before := time.Now().Add(d - time.Second)
	ok, at, _ := IsRateLimitDetail(arle)
	if !ok {
		t.Fatalf("expected rate-limited; err = %v", arle)
	}
	if at.Before(before) {
		t.Errorf("reset time = %v, want >= %v", at, before)
	}
}

func TestIsRateLimitAbuseWithoutRetryAfter(t *testing.T) {
	u, _ := url.Parse("https://api.github.com/repos/o/r/issues")
	arle := &gogithub.AbuseRateLimitError{
		Message: "secondary rate limit",
		Response: &http.Response{
			Request:    &http.Request{Method: http.MethodGet, URL: u},
			StatusCode: http.StatusForbidden,
		},
	}
	ok, at, _ := IsRateLimitDetail(arle)
	if !ok {
		t.Fatalf("expected rate-limited; err = %v", arle)
	}
	if !at.IsZero() {
		t.Errorf("reset time = %v, want zero (no Retry-After)", at)
	}
}

func TestIsRateLimitStringFallback(t *testing.T) {
	// Mirrors what a Gitea/Forgejo/GitLab backend can surface — typed
	// errors are unavailable, only the message string is.
	cases := []struct {
		name string
		msg  string
		want bool
	}{
		{"primary message", "list branches: 403 API rate limit exceeded", true},
		{"secondary message", "GET /issues: secondary rate limit hit", true},
		{"429 status", "GET /repos/o/r/pulls: 429 Too Many Requests", true},
		{"ratelimited single word", "ratelimited by upstream", true},
		{"unrelated 500", "GET /repos/o/r: 500 internal server error", false},
		{"unrelated 403", "GET /repos/o/r: 403 forbidden (token lacks scope)", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ok, _, _ := IsRateLimitDetail(errors.New(tc.msg))
			if ok != tc.want {
				t.Errorf("IsRateLimitDetail(%q) = %v, want %v", tc.msg, ok, tc.want)
			}
		})
	}
}

func TestIsRateLimitParsesResetIn(t *testing.T) {
	before := time.Now().Add(25 * time.Second)
	err := errors.New("GET /branches: 403 API rate limit exceeded [rate reset in 27s]")
	ok, at, _ := IsRateLimitDetail(err)
	if !ok {
		t.Fatalf("expected rate-limited; err = %v", err)
	}
	if at.Before(before) {
		t.Errorf("reset time = %v, want >= %v", at, before)
	}
}

// TestIsRateLimitDetailClassifiesKind locks in the kind classification the
// Web UI banner needs (issue #511): primary on X-RateLimit-Reset / typed
// *RateLimitError, secondary on Retry-After / typed *AbuseRateLimitError,
// unknown on the text-only fallback.
func TestIsRateLimitDetailClassifiesKind(t *testing.T) {
	t.Run("primary typed", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodGet, "https://api.github.com/x", nil)
		rle := &gogithub.RateLimitError{
			Rate:     gogithub.Rate{Reset: gogithub.Timestamp{Time: time.Now().Add(time.Minute)}},
			Response: &http.Response{Request: req, StatusCode: http.StatusForbidden},
		}
		ok, _, k := IsRateLimitDetail(rle)
		if !ok || k != RateLimitPrimary {
			t.Errorf("got kind=%q ok=%v, want primary/true", k, ok)
		}
	})
	t.Run("secondary typed", func(t *testing.T) {
		d := 30 * time.Second
		u, _ := url.Parse("https://api.github.com/x")
		arle := &gogithub.AbuseRateLimitError{
			RetryAfter: &d,
			Response:   &http.Response{Request: &http.Request{Method: http.MethodGet, URL: u}, StatusCode: http.StatusForbidden},
		}
		ok, _, k := IsRateLimitDetail(arle)
		if !ok || k != RateLimitSecondary {
			t.Errorf("got kind=%q ok=%v, want secondary/true", k, ok)
		}
	})
	t.Run("text fallback unknown", func(t *testing.T) {
		ok, _, k := IsRateLimitDetail(errors.New("GET /x: 429 too many requests"))
		if !ok || k != RateLimitUnknown {
			t.Errorf("got kind=%q ok=%v, want unknown/true", k, ok)
		}
	})
}

// TestHTTPRateLimitErrorMessage locks in the human-readable Error() form.
// The message is what surfaces in slog / the Web UI banner when a forge
// hits us with a rate-limit response, so it must include both the resource
// and the reset hint.
func TestHTTPRateLimitErrorMessage(t *testing.T) {
	e := &httpRateLimitError{
		statusCode: http.StatusForbidden,
		resource:   "GET /repos/o/r/pulls",
		resetAt:    time.Now().Add(30 * time.Second),
		kind:       RateLimitPrimary,
	}
	msg := e.Error()
	if !strings.Contains(msg, "403") || !strings.Contains(msg, "GET /repos/o/r/pulls") || !strings.Contains(msg, "rate reset in") {
		t.Errorf("Error() = %q; expected status, resource and reset hint", msg)
	}

	e2 := &httpRateLimitError{statusCode: 429, resource: "list PRs"}
	if got := e2.Error(); !strings.Contains(got, "rate reset unknown") {
		t.Errorf("Error() with zero resetAt = %q, want 'rate reset unknown'", got)
	}
}

func TestIsRateLimitParseMinutesAndHours(t *testing.T) {
	cases := []struct {
		msg string
		min time.Duration
		max time.Duration
	}{
		{"hit a rate limit [rate reset in 2m]", 110 * time.Second, 130 * time.Second},
		{"hit a rate limit [rate reset in 1h]", 59 * time.Minute, 61 * time.Minute},
	}
	for _, tc := range cases {
		t.Run(tc.msg, func(t *testing.T) {
			ok, at, _ := IsRateLimitDetail(errors.New(tc.msg))
			if !ok {
				t.Fatalf("expected rate-limited")
			}
			d := time.Until(at)
			if d < tc.min || d > tc.max {
				t.Errorf("reset in %v, want between %v and %v", d, tc.min, tc.max)
			}
		})
	}
}
