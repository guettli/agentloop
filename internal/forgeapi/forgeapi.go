// Package forgeapi instruments every forge HTTP call agentloop makes so the
// daemon can answer "which endpoint/loop/repo drives the most calls" and "what
// is the cache hit ratio per cache" — the prerequisite for cutting
// secondary-rate-limit bursts and proving cache wins (issue #512).
//
// The package is intentionally tiny: it does not depend on internal/metrics
// (so the metrics package can implement Observer without an import cycle) and
// it does not depend on go-github / the forge library (so it can wrap any
// http.RoundTripper a forge backend hands us).
//
// The data flow is:
//
//	loop Runner → ctx with WithLoop(ctx, loopName)
//	            → tracker.Client.httpClient (Transport wraps the underlying RT)
//	            → Transport.RoundTrip records (method, route, repo, loop,
//	              status, duration, ratelimit-remaining) to Observer
//
// CachedClient additionally calls Observer.RecordCache(name, hit) for each of
// its lookups so the cache-hit ratio rolls up in the same registry.
package forgeapi

import (
	"context"
	"net/http"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Observer collects forge API call statistics. Implementations must be safe
// for concurrent use. A nil Observer is treated as a no-op by helpers in this
// package, so callers do not need to nil-check at every site.
type Observer interface {
	// RecordCall reports one completed HTTP request to the forge. duration is
	// the wall-clock time the request took (network + decode is included
	// where the caller measures around the body read); statusCode is 0 when
	// the transport itself errored before producing a response.
	RecordCall(c CallEvent)

	// RecordRateLimit reports the post-call rate-limit budget. Implementations
	// typically expose this as a gauge so a Grafana panel can correlate
	// bursts with throttling. The same headers are reported here as on the
	// CallEvent — callers may ignore one or the other.
	RecordRateLimit(r RateLimitEvent)

	// RecordCache reports one cache lookup. result is "hit" or "miss"; cache
	// is a short, low-cardinality name like "list_open_prs".
	RecordCache(cache, result string)
}

// CallEvent is the per-request observation handed to Observer.RecordCall.
//
// Route is a normalised path template (e.g. /repos/{owner}/{repo}/issues/{n})
// so cardinality stays bounded — never embed raw owner/repo/numbers/SHAs in a
// label value, that would explode the Prometheus series count.
//
// Loop is the loop name extracted from the request context (LoopFromContext);
// callers may set "" when no loop is attributed (e.g. an interactive WebUI
// call).
//
// Op names the agentloop function that issued the call (e.g.
// "tracker.ListOpenPRsConditional"), so `sum by (op)` ranks code paths by call
// volume and disambiguates callers that share a route (issue #620). It is "" when
// the issuer could not be attributed to an agentloop frame.
type CallEvent struct {
	Method     string
	Route      string
	Repo       string // "owner/repo", or "" when unknown (e.g. /user)
	Loop       string
	Op         string
	StatusCode int
	Duration   time.Duration
	BytesIn    int64 // request body size, 0 when unknown
	BytesOut   int64 // response body size, 0 when unknown
}

// RateLimitEvent carries the post-call rate-limit headers parsed from the
// forge response. A zero Limit means the response did not surface a primary
// rate-limit budget (e.g. a GitLab call, or a 404 returned before the limit
// middleware ran).
//
// Resource distinguishes the primary REST budget ("core"), the search budget
// ("search"), the secondary anti-abuse budget ("secondary") and "" when the
// forge did not name one. The label keeps the gauge series count bounded
// regardless of how many endpoints touch each budget.
type RateLimitEvent struct {
	Repo      string
	Loop      string
	Resource  string
	Remaining int64
	Limit     int64
	Used      int64
}

// HasBudget reports whether r carries a meaningful primary rate-limit budget.
// A zero Limit is the "no budget surfaced" sentinel.
func (r RateLimitEvent) HasBudget() bool { return r.Limit > 0 }

// ctxKey identifies values stashed in a request context by this package.
type ctxKey int

const (
	loopCtxKey ctxKey = iota + 1
	opCtxKey
)

// WithLoop returns a copy of ctx that carries loop as the attribution label
// for any forge call issued under it. The empty string clears the attribution.
func WithLoop(ctx context.Context, loop string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, loopCtxKey, loop)
}

// LoopFromContext returns the loop name set by WithLoop, or "" when none.
func LoopFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if v, _ := ctx.Value(loopCtxKey).(string); v != "" {
		return v
	}
	return ""
}

// WithOp returns a copy of ctx that carries op as the issuing-code attribution
// for any forge call issued under it, overriding the stack-based auto-detection
// (issue #620). Use it when the auto-detected function name is not the
// meaningful caller. The empty string clears the override.
func WithOp(ctx context.Context, op string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, opCtxKey, op)
}

// OpFromContext returns the op set by WithOp, or "" when none.
func OpFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if v, _ := ctx.Value(opCtxKey).(string); v != "" {
		return v
	}
	return ""
}

// agentloopModulePrefix is the import-path prefix of this module's packages;
// callerOp uses it to find the first application frame in a call stack.
const agentloopModulePrefix = "github.com/guettli/agentloop/"

// callerOp walks the current call stack and returns a short identifier for the
// first agentloop frame that issued the forge request — the function that
// called into the forge library / go-github / the direct REST helpers. Frames
// inside this package (the transport itself) and the runtime / net-http / forge
// library are skipped, so the label lands on the meaningful issuer (e.g.
// "tracker.ListOpenPRsConditional"), disambiguating callers that share a route.
// Returns "" when no agentloop frame is found.
func callerOp() string {
	var pcs [40]uintptr
	// Skip runtime.Callers and callerOp; RoundTrip and any other forgeapi frames
	// are filtered by the package check below, so no meaningful caller is missed.
	n := runtime.Callers(2, pcs[:])
	if n == 0 {
		return ""
	}
	frames := runtime.CallersFrames(pcs[:n])
	// Skip frames in this package precisely (the trailing dot bounds the match to
	// the forgeapi package itself, not a hypothetical forgeapi* sibling).
	const selfPkg = agentloopModulePrefix + "internal/forgeapi."
	for {
		f, more := frames.Next()
		if strings.HasPrefix(f.Function, agentloopModulePrefix) &&
			!strings.HasPrefix(f.Function, selfPkg) {
			return shortOp(f.Function)
		}
		if !more {
			break
		}
	}
	return ""
}

// shortOp trims a fully-qualified function name to a compact "pkg.Func" form:
// it drops the module path and the internal/ prefix, and collapses the receiver
// so both "tracker.(*Client).ListOpenPRs" and "tracker.(*CachedClient).X"
// render as "tracker.ListOpenPRs" / "tracker.X".
func shortOp(fn string) string {
	fn = strings.TrimPrefix(fn, agentloopModulePrefix)
	fn = strings.TrimPrefix(fn, "internal/")
	// Collapse a "pkg.(*Recv).Method" receiver to "pkg.Method".
	if i := strings.Index(fn, ".("); i >= 0 {
		if j := strings.LastIndex(fn, ")."); j >= 0 && j > i {
			fn = fn[:i] + "." + fn[j+2:]
		}
	}
	return fn
}

// NormalizeRoute turns a raw request path (with query) into a low-cardinality
// route template. It strips API-version prefixes (/api/v1, /api/v3, /api/v4),
// replaces the repo segment with {owner}/{repo}, replaces id-like segments
// with {n}, replaces 40-char hex with {sha}, and drops the query string.
//
// Examples:
//
//	GET /repos/foo/bar/issues/42/comments?per_page=100
//	    → /repos/{owner}/{repo}/issues/{n}/comments
//	GET /api/v4/projects/123/issues/45
//	    → /projects/{n}/issues/{n}
//	GET /repos/foo/bar/branches/issue-512-fix
//	    → /repos/{owner}/{repo}/branches/{branch}
//
// Unknown paths fall through unchanged so an instrumented host adding a new
// endpoint shows up under its raw template rather than disappearing.
func NormalizeRoute(rawPath string) string {
	// Drop the query/fragment.
	if i := strings.IndexAny(rawPath, "?#"); i >= 0 {
		rawPath = rawPath[:i]
	}
	if rawPath == "" {
		return "/"
	}

	parts := strings.Split(rawPath, "/")
	// strings.Split on "/repos/..." yields ["", "repos", ...]; preserve the
	// leading "" so we re-emit a leading slash later.

	// Strip "api/v{N}" or "api/v1" version prefix that some forges use.
	if len(parts) >= 3 && parts[1] == "api" && isVersionToken(parts[2]) {
		parts = append([]string{""}, parts[3:]...)
	}

	for i := range parts {
		if parts[i] == "" {
			continue
		}
		// Substitute by the segment that precedes this one: that is what gives
		// the path its meaning ("/issues/42" → /issues/{n}, "/labels/bug" →
		// /labels/{name}). Then fall back to numeric / SHA detection.
		prev := ""
		if i > 0 {
			prev = parts[i-1]
		}
		if placeholder, ok := segmentTemplate(prev, parts[i]); ok {
			parts[i] = placeholder
			continue
		}
		if isNumericID(parts[i]) {
			parts[i] = "{n}"
			continue
		}
		if isSHA(parts[i]) {
			parts[i] = "{sha}"
		}
	}

	// "repos/{owner}/{repo}" — the two path components after "repos" are the
	// owner and repo name. parts[0] is "" (leading slash); parts[1]=="repos".
	if len(parts) >= 4 && parts[1] == "repos" {
		parts[2] = "{owner}"
		parts[3] = "{repo}"
	}

	out := strings.Join(parts, "/")
	if out == "" {
		return "/"
	}
	return out
}

// segmentTemplate returns a placeholder for value when the preceding segment
// names a known container. The intent is to bound cardinality regardless of
// how exotic an id is — issue numbers, label names, branch names with slashes,
// SHAs, user logins — without enumerating every value the forge might emit.
//
// "Numeric containers" (issues, pulls, …) only template when value is itself
// numeric so /issues/comments/{n} (a sub-resource) does not get mis-templated
// as /issues/{n}/{n}. "Name containers" (labels, branches, …) template
// regardless because the value can take any shape.
func segmentTemplate(prev, value string) (string, bool) {
	switch prev {
	case "issues", "pulls", "milestones", "releases", "runs",
		"workflows", "hooks", "events", "reviews",
		"reactions", "deployments", "check-runs", "check-suites",
		"merge_requests", "repository_invitations":
		if isNumericID(value) {
			return "{n}", true
		}
	case "comments":
		// A comment id is numeric; a path like "issues/{n}/comments" should
		// leave the trailing /comments as-is, but
		// /repos/{owner}/{repo}/issues/comments/{n} uses /comments as a
		// collection. Only template numeric values.
		if isNumericID(value) {
			return "{n}", true
		}
	case "branches", "refs", "tags":
		return "{branch}", true
	case "labels":
		return "{name}", true
	case "users", "orgs":
		return "{login}", true
	case "commits", "statuses", "compare", "git", "trees", "blobs":
		if isSHA(value) {
			return "{sha}", true
		}
	case "projects", "groups":
		if isNumericID(value) {
			return "{n}", true
		}
	}
	return "", false
}

func isVersionToken(s string) bool {
	if !strings.HasPrefix(s, "v") || len(s) < 2 {
		return false
	}
	for _, r := range s[1:] {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func isNumericID(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// isSHA reports whether s is a 7-to-40 char lowercase hex blob — the shapes
// commits, trees and blobs take on GitHub/GitLab/Gitea APIs.
func isSHA(s string) bool {
	if len(s) < 7 || len(s) > 40 {
		return false
	}
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9':
		case r >= 'a' && r <= 'f':
		default:
			return false
		}
	}
	return true
}

// ParseRateLimit reads the rate-limit headers off an HTTP response and returns
// a RateLimitEvent. Header coverage:
//
//   - GitHub: X-RateLimit-Limit/Remaining/Used + X-RateLimit-Resource
//   - GitLab: RateLimit-Limit/Remaining (no "used"; derived)
//   - Gitea/Forgejo: same shape as GitHub but typically without Resource
//
// Returns a zero (no-budget) event when neither shape is present.
func ParseRateLimit(h http.Header) RateLimitEvent {
	var e RateLimitEvent
	if v := h.Get("X-RateLimit-Limit"); v != "" {
		e.Limit, _ = strconv.ParseInt(v, 10, 64)
		e.Remaining, _ = strconv.ParseInt(h.Get("X-RateLimit-Remaining"), 10, 64)
		e.Used, _ = strconv.ParseInt(h.Get("X-RateLimit-Used"), 10, 64)
		e.Resource = h.Get("X-RateLimit-Resource")
		if e.Resource == "" {
			e.Resource = "core"
		}
		return e
	}
	if v := h.Get("RateLimit-Limit"); v != "" {
		e.Limit, _ = strconv.ParseInt(v, 10, 64)
		e.Remaining, _ = strconv.ParseInt(h.Get("RateLimit-Remaining"), 10, 64)
		// GitLab does not surface "used"; derive so the gauge stays consistent.
		if e.Limit > 0 && e.Remaining >= 0 {
			e.Used = e.Limit - e.Remaining
		}
		e.Resource = "core"
	}
	return e
}

// SplitRepo returns the "owner/repo" pair embedded in a forge API path, or
// ("", false) when the path does not address a single repository. It matches
// /repos/{owner}/{repo}/... (GitHub/Gitea/Forgejo) and /api/v4/projects/{n}
// (GitLab; the project id is not a slash-separated owner/repo, so we report
// it as "project/{n}" so the metric can still attribute calls to one project).
func SplitRepo(rawPath string) (string, bool) {
	u, err := url.Parse(rawPath)
	if err != nil {
		return "", false
	}
	parts := strings.Split(u.Path, "/")
	for i := 0; i+2 < len(parts); i++ {
		if parts[i] == "repos" && parts[i+1] != "" && parts[i+2] != "" {
			return parts[i+1] + "/" + parts[i+2], true
		}
	}
	for i := 0; i+1 < len(parts); i++ {
		if parts[i] == "projects" && parts[i+1] != "" {
			return "project/" + parts[i+1], true
		}
	}
	return "", false
}
