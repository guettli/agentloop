package tracker

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sync"
	"time"

	forges "github.com/git-pkgs/forge"
)

// ReviewFeedbackKind tells a submitted PR review apart from one of its inline
// (line-level) comments. The two live on different forge endpoints with
// separate ID sequences, so callers keep one watermark per kind (issue #1432).
type ReviewFeedbackKind string

const (
	// ReviewKindReview is a submitted review (GET /pulls/{n}/reviews): the
	// object "Request changes" / "Approve" / `gh pr review` creates.
	ReviewKindReview ReviewFeedbackKind = "review"
	// ReviewKindComment is an inline review-thread comment
	// (GET /pulls/{n}/comments), anchored to a file and line.
	ReviewKindComment ReviewFeedbackKind = "review_comment"
)

// Review states, normalised to GitHub's upper-case spelling.
const (
	ReviewStateApproved         = "APPROVED"
	ReviewStateChangesRequested = "CHANGES_REQUESTED"
	ReviewStateCommented        = "COMMENTED"
	ReviewStateDismissed        = "DISMISSED"
	ReviewStatePending          = "PENDING"
)

// ReviewFeedback is one review or inline review comment on a PR. Neither shows
// up in ListPRComments, which returns only the PR's conversation comments.
type ReviewFeedback struct {
	Kind ReviewFeedbackKind
	ID   int64
	// State is the review verdict (ReviewState*); empty for inline comments.
	State  string
	Author string
	Body   string
	// Path and Line locate an inline comment; Line is 0 when the forge did not
	// report one (e.g. a comment on an outdated diff).
	Path      string
	Line      int
	HTMLURL   string
	CreatedAt time.Time
}

// ReviewFeedbackLister is implemented by trackers that can list PR reviews.
// It is optional rather than part of Tracker so test doubles that have no
// notion of reviews keep compiling and simply report none.
type ReviewFeedbackLister interface {
	ListPRReviewFeedback(ctx context.Context, prNumber int) ([]ReviewFeedback, error)
}

var _ ReviewFeedbackLister = (*Client)(nil)

// reviewPageSize is the per_page used for both GitHub listings. A listing that
// fills a whole page is fetched in full every time and never cached, because
// the first page's ETag would not change when later pages do.
const reviewPageSize = 100

// reviewCacheEntry is the last full response of one listing, replayed when a
// conditional request comes back 304.
type reviewCacheEntry struct {
	etag  string
	items []ReviewFeedback
}

// reviewCache holds the per-(listing, PR) conditional-request state. It is in
// memory only: a restart costs one full fetch per PR.
type reviewCache struct {
	mu      sync.Mutex
	entries map[string]reviewCacheEntry
}

func (rc *reviewCache) get(key string) (reviewCacheEntry, bool) {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	e, ok := rc.entries[key]
	return e, ok
}

func (rc *reviewCache) put(key string, e reviewCacheEntry) {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	if rc.entries == nil {
		rc.entries = map[string]reviewCacheEntry{}
	}
	if e.etag == "" {
		delete(rc.entries, key)
		return
	}
	rc.entries[key] = e
}

// ListPRReviewFeedback returns the submitted reviews and inline review
// comments on PR prNumber, oldest first within each kind. On GitHub both
// listings are conditional requests against the last-seen ETag, so polling
// an unchanged PR every tick costs no REST quota (a 304 is free). Other forges
// go through the forge library and report reviews only.
func (c *Client) ListPRReviewFeedback(ctx context.Context, prNumber int) ([]ReviewFeedback, error) {
	if c.forgeType != forges.GitHub {
		return c.listForgeReviews(ctx, prNumber)
	}
	reviews, err := c.githubReviewListing(ctx, prNumber, "reviews", decodeGitHubReviews)
	if err != nil {
		return nil, err
	}
	comments, err := c.githubReviewListing(ctx, prNumber, "comments", decodeGitHubReviewComments)
	if err != nil {
		return nil, err
	}
	return append(reviews, comments...), nil
}

func (c *Client) listForgeReviews(ctx context.Context, prNumber int) ([]ReviewFeedback, error) {
	rs, err := c.forge.Reviews().List(ctx, c.owner, c.repo, prNumber, forges.ListReviewOpts{})
	if err != nil {
		return nil, err
	}
	out := make([]ReviewFeedback, 0, len(rs))
	for _, r := range rs {
		out = append(out, ReviewFeedback{
			Kind:      ReviewKindReview,
			ID:        r.ID,
			State:     normalizeForgeReviewState(r.State),
			Author:    r.Author.Login,
			Body:      r.Body,
			HTMLURL:   r.HTMLURL,
			CreatedAt: r.SubmittedAt,
		})
	}
	return out, nil
}

func normalizeForgeReviewState(s forges.ReviewState) string {
	switch s {
	case forges.ReviewApproved:
		return ReviewStateApproved
	case forges.ReviewChangesRequested:
		return ReviewStateChangesRequested
	case forges.ReviewCommented:
		return ReviewStateCommented
	case forges.ReviewDismissed:
		return ReviewStateDismissed
	case forges.ReviewPending:
		return ReviewStatePending
	default:
		return string(s)
	}
}

// githubReviewListing fetches every page of /pulls/{n}/{endpoint}. The first
// page is conditional when a cached ETag exists and the cached listing fit in
// one page.
func (c *Client) githubReviewListing(ctx context.Context, prNumber int, endpoint string,
	decode func(*http.Response) ([]ReviewFeedback, int, error)) ([]ReviewFeedback, error) {
	key := fmt.Sprintf("%s/%d", endpoint, prNumber)
	cached, hasCached := c.reviews.get(key)
	var all []ReviewFeedback
	for page := 1; ; page++ {
		u := fmt.Sprintf("%s/repos/%s/%s/pulls/%d/%s?per_page=%d&page=%d",
			c.githubAPIBase(), url.PathEscape(c.owner), url.PathEscape(c.repo),
			prNumber, endpoint, reviewPageSize, page)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, fmt.Errorf("build %s request: %w", endpoint, err)
		}
		prevEtag := ""
		if page == 1 && hasCached {
			prevEtag = cached.etag
		}
		c.applyConditionalHeaders(req, prevEtag)
		items, n, etag, notModified, err := c.doReviewPage(req, endpoint, prNumber, decode)
		if err != nil {
			return nil, err
		}
		if notModified {
			return append([]ReviewFeedback(nil), cached.items...), nil
		}
		all = append(all, items...)
		if n < reviewPageSize {
			if page == 1 {
				c.reviews.put(key, reviewCacheEntry{etag: etag, items: append([]ReviewFeedback(nil), items...)})
			} else {
				c.reviews.put(key, reviewCacheEntry{})
			}
			return all, nil
		}
	}
}

func (c *Client) doReviewPage(req *http.Request, endpoint string, prNumber int,
	decode func(*http.Response) ([]ReviewFeedback, int, error)) (items []ReviewFeedback, n int, etag string, notModified bool, err error) {
	resp, err := c.http().Do(req)
	if err != nil {
		return nil, 0, "", false, fmt.Errorf("list PR #%d %s: %w", prNumber, endpoint, err)
	}
	defer func() { _ = resp.Body.Close() }()
	c.noteTokenExpiryHeader(resp.Header)
	switch resp.StatusCode {
	case http.StatusNotModified:
		return nil, 0, "", true, nil
	case http.StatusOK:
	case http.StatusNotFound:
		return nil, 0, "", false, forges.ErrNotFound
	case http.StatusForbidden, http.StatusTooManyRequests:
		return nil, 0, "", false, newHTTPRateLimitError(resp, c.owner+"/"+c.repo)
	case http.StatusUnauthorized:
		return nil, 0, "", false, newHTTPAuthError(resp, c.owner+"/"+c.repo)
	default:
		return nil, 0, "", false, fmt.Errorf("list PR #%d %s: HTTP %d", prNumber, endpoint, resp.StatusCode)
	}
	items, n, err = decode(resp)
	if err != nil {
		return nil, 0, "", false, fmt.Errorf("decode PR #%d %s: %w", prNumber, endpoint, err)
	}
	return items, n, resp.Header.Get("ETag"), false, nil
}

type githubUserJSON struct {
	Login string `json:"login"`
}

func decodeGitHubReviews(resp *http.Response) ([]ReviewFeedback, int, error) {
	var raw []struct {
		ID          int64          `json:"id"`
		State       string         `json:"state"`
		Body        string         `json:"body"`
		User        githubUserJSON `json:"user"`
		HTMLURL     string         `json:"html_url"`
		SubmittedAt time.Time      `json:"submitted_at"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, 0, err
	}
	out := make([]ReviewFeedback, 0, len(raw))
	for _, r := range raw {
		out = append(out, ReviewFeedback{
			Kind:      ReviewKindReview,
			ID:        r.ID,
			State:     r.State,
			Author:    r.User.Login,
			Body:      r.Body,
			HTMLURL:   r.HTMLURL,
			CreatedAt: r.SubmittedAt,
		})
	}
	return out, len(raw), nil
}

func decodeGitHubReviewComments(resp *http.Response) ([]ReviewFeedback, int, error) {
	var raw []struct {
		ID           int64          `json:"id"`
		Body         string         `json:"body"`
		User         githubUserJSON `json:"user"`
		Path         string         `json:"path"`
		Line         *int           `json:"line"`
		OriginalLine *int           `json:"original_line"`
		HTMLURL      string         `json:"html_url"`
		CreatedAt    time.Time      `json:"created_at"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, 0, err
	}
	out := make([]ReviewFeedback, 0, len(raw))
	for _, r := range raw {
		line := 0
		if r.Line != nil {
			line = *r.Line
		} else if r.OriginalLine != nil {
			line = *r.OriginalLine
		}
		out = append(out, ReviewFeedback{
			Kind:      ReviewKindComment,
			ID:        r.ID,
			Author:    r.User.Login,
			Body:      r.Body,
			Path:      r.Path,
			Line:      line,
			HTMLURL:   r.HTMLURL,
			CreatedAt: r.CreatedAt,
		})
	}
	return out, len(raw), nil
}

// ListPRReviewFeedback passes through to the underlying client: reviews are
// not mirrored, and the GitHub client's own conditional requests already make
// an unchanged PR free to poll.
func (c *CachedClient) ListPRReviewFeedback(ctx context.Context, prNumber int) ([]ReviewFeedback, error) {
	if l, ok := c.under.(ReviewFeedbackLister); ok {
		return l.ListPRReviewFeedback(ctx, prNumber)
	}
	return nil, nil
}
