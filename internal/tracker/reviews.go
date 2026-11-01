package tracker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	forges "github.com/git-pkgs/forge"
)

// ReviewFeedbackKind tells a submitted PR review apart from one of its inline
// (line-level) comments. The two live on different forge endpoints with
// separate ID sequences (issue #1432).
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
	// ReviewID is the review an inline comment belongs to (every GitHub inline
	// comment, replies included, is posted as part of one); 0 for reviews.
	ReviewID int64
	// State is the review verdict (ReviewState*); empty for inline comments.
	State  string
	Author string
	// FromSelf marks feedback written by the account this tracker
	// authenticates as — the loop's own bot, e.g. the agent replying in an
	// inline thread. It must never count as reviewer feedback.
	FromSelf bool
	Body     string
	// Path and Line locate an inline comment; Line is 0 when the forge did not
	// report one.
	Path    string
	Line    int
	HTMLURL string
	// SubmittedAt is when a review was submitted; zero while it is pending.
	SubmittedAt time.Time
	// CreatedAt is when an inline comment was drafted. Its review may have
	// been submitted much later, which is why the loop never orders feedback
	// by this or by ID.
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

// reviewCache holds the per-listing conditional-request state, and
// selfLogins the token-owner login per token. Both are package-level rather
// than per-Client so a caller that rebuilds its Client every tick (the
// scheduler) still gets 304s and a single GET /user.
var (
	reviewCacheMu sync.Mutex
	reviewCache   = map[string]reviewCacheEntry{}
	selfLogins    = map[string]selfLoginEntry{}
)

// selfLoginEntry is a cached GET /user result. A failed lookup is cached too
// (login "", with a retry time), so a token that cannot call /user — an
// Actions or App installation token answers 403 — costs one request per
// selfLoginRetry instead of one per poll.
type selfLoginEntry struct {
	login      string
	retryAfter time.Time
}

const selfLoginRetry = 15 * time.Minute

func reviewCacheGet(key string) (reviewCacheEntry, bool) {
	reviewCacheMu.Lock()
	defer reviewCacheMu.Unlock()
	e, ok := reviewCache[key]
	return e, ok
}

func reviewCachePut(key string, e reviewCacheEntry) {
	reviewCacheMu.Lock()
	defer reviewCacheMu.Unlock()
	if e.etag == "" {
		delete(reviewCache, key)
		return
	}
	reviewCache[key] = e
}

// selfLogin returns the login of the account c's token belongs to, fetched
// once per token. A failed lookup returns "" and is retried after
// selfLoginRetry; the first failure per token is logged, because without the
// login the loop cannot tell the bot's own inline replies from a reviewer's
// unless Config.BotUsername names it.
func (c *Client) selfLogin(ctx context.Context) string {
	sum := sha256.Sum256([]byte(c.githubAPIBase() + "\x00" + c.token))
	key := hex.EncodeToString(sum[:])
	reviewCacheMu.Lock()
	e, ok := selfLogins[key]
	reviewCacheMu.Unlock()
	if ok && (e.login != "" || time.Now().Before(e.retryAfter)) {
		return e.login
	}
	login, err := c.githubAuthenticatedLogin(ctx)
	if err != nil || login == "" {
		if !ok {
			slog.WarnContext(ctx, "cannot resolve the forge token's own login; PR review feedback from the bot itself is only filtered when botUsername is set",
				"component", "tracker", "repo", c.owner+"/"+c.repo, "err", err)
		}
		login = ""
	}
	reviewCacheMu.Lock()
	selfLogins[key] = selfLoginEntry{login: login, retryAfter: time.Now().Add(selfLoginRetry)}
	reviewCacheMu.Unlock()
	return login
}

// ListPRReviewFeedback returns the reviews and inline review comments on PR
// prNumber. On GitHub both listings are conditional requests against the
// last-seen ETag, so polling an unchanged PR costs no REST quota (a 304 is
// free). Gitea/Forgejo list reviews through the forge library. Other forges
// report nothing: the forge library's GitLab and Bitbucket "reviews" are
// approvals and participants with no ID or body, so polling them would only
// cost requests.
func (c *Client) ListPRReviewFeedback(ctx context.Context, prNumber int) ([]ReviewFeedback, error) {
	switch c.forgeType {
	case forges.GitHub:
	case forges.Gitea, forges.Forgejo:
		return c.listForgeReviews(ctx, prNumber)
	default:
		return nil, nil
	}
	reviews, err := c.githubReviewListing(ctx, prNumber, "reviews", decodeGitHubReviews)
	if err != nil {
		return nil, err
	}
	comments, err := c.githubReviewListing(ctx, prNumber, "comments", decodeGitHubReviewComments)
	if err != nil {
		return nil, err
	}
	out := append(reviews, comments...)
	if self := c.selfLogin(ctx); self != "" {
		for i := range out {
			out[i].FromSelf = strings.EqualFold(out[i].Author, self)
		}
	}
	return out, nil
}

func (c *Client) listForgeReviews(ctx context.Context, prNumber int) ([]ReviewFeedback, error) {
	rs, err := c.forge.Reviews().List(ctx, c.owner, c.repo, prNumber, forges.ListReviewOpts{})
	if err != nil {
		return nil, err
	}
	out := make([]ReviewFeedback, 0, len(rs))
	for _, r := range rs {
		out = append(out, ReviewFeedback{
			Kind:        ReviewKindReview,
			ID:          r.ID,
			State:       normalizeForgeReviewState(r.State),
			Author:      r.Author.Login,
			Body:        r.Body,
			HTMLURL:     r.HTMLURL,
			SubmittedAt: r.SubmittedAt,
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
// page is conditional when a cached ETag exists; the cache only ever holds a
// listing that fit in one page.
func (c *Client) githubReviewListing(ctx context.Context, prNumber int, endpoint string,
	decode func(*http.Response) ([]ReviewFeedback, int, error)) ([]ReviewFeedback, error) {
	base := fmt.Sprintf("%s/repos/%s/%s/pulls/%d/%s",
		c.githubAPIBase(), url.PathEscape(c.owner), url.PathEscape(c.repo), prNumber, endpoint)
	cached, hasCached := reviewCacheGet(base)
	var all []ReviewFeedback
	for page := 1; ; page++ {
		u := fmt.Sprintf("%s?per_page=%d&page=%d", base, reviewPageSize, page)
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
			entry := reviewCacheEntry{}
			if page == 1 {
				entry = reviewCacheEntry{etag: etag, items: append([]ReviewFeedback(nil), items...)}
			}
			reviewCachePut(base, entry)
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
		SubmittedAt *time.Time     `json:"submitted_at"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, 0, err
	}
	out := make([]ReviewFeedback, 0, len(raw))
	for _, r := range raw {
		fb := ReviewFeedback{
			Kind:    ReviewKindReview,
			ID:      r.ID,
			State:   r.State,
			Author:  r.User.Login,
			Body:    r.Body,
			HTMLURL: r.HTMLURL,
		}
		if r.SubmittedAt != nil {
			fb.SubmittedAt = *r.SubmittedAt
		}
		out = append(out, fb)
	}
	return out, len(raw), nil
}

func decodeGitHubReviewComments(resp *http.Response) ([]ReviewFeedback, int, error) {
	var raw []struct {
		ID           int64          `json:"id"`
		ReviewID     int64          `json:"pull_request_review_id"`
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
			ReviewID:  r.ReviewID,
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
