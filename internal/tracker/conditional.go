package tracker

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	forges "github.com/git-pkgs/forge"
)

// conditionalTracker is the optional capability the CachedClient probes for on
// the underlying Tracker. It exposes the hot list/probe calls in a form that
// carries an ETag so the per-tick poll path can issue GitHub conditional
// requests and pay near-zero quota when the resource is unchanged (issue
// #555). It is intentionally NOT part of the Tracker interface: test fakes can
// continue to implement only the unconditional shape, and the CachedClient
// transparently falls back to the unconditional method when the underlying
// does not advertise the capability.
type conditionalTracker interface {
	ListWorkflowRunsConditional(ctx context.Context, prevEtag string) (runs []WorkflowRun, notModified bool, etag string, err error)
	ListOpenPRsConditional(ctx context.Context, prevEtag string) (prs []PR, notModified bool, etag string, err error)
	CheckRepoWriteAccessConditional(ctx context.Context, prevEtag string) (notModified bool, etag string, err error)
}

// conditionalIssueLister is the optional capability CachedClient.FetchIssuesByLabel
// (the mirror resync's ListFetcher) probes for. It carries an ETag so ColdSync
// and the hourly resync issue GitHub conditional requests per watched label and
// pay near-zero quota when the label's issue set is unchanged (issue #613).
// Kept out of the Tracker interface so test fakes need not implement it — the
// CachedClient falls back to the unconditional ListIssuesByLabel when absent.
type conditionalIssueLister interface {
	ListIssuesByLabelConditional(ctx context.Context, label, prevEtag string) (issues []forges.Issue, notModified bool, etag string, err error)
}

// ListIssuesByLabelConditional is the conditional-request form of
// ListIssuesByLabel(state=all) used by the mirror resync. On non-GitHub
// backends it returns the unconditional listing (notModified=false, etag="") so
// the caller behaves as before. On a 304 it returns notModified=true and no
// issues — the caller leaves the already-mirrored rows untouched. On a 200 it
// returns the label's issues plus the server ETag to persist for next time.
//
// The probe sorts by updated-desc so every issue that changed since the last
// resync (created, edited, (un)labeled, closed) sits on the first page: an
// unchanged set therefore revalidates as a single 304, and a changed set whose
// first page is complete is parsed in place. Only a label whose listing spans
// more than one page (>100 all-state issues) falls back to the paginated
// cross-forge path for the authoritative full set.
func (c *Client) ListIssuesByLabelConditional(ctx context.Context, label, prevEtag string) ([]forges.Issue, bool, string, error) {
	if c.forgeType != forges.GitHub {
		issues, err := c.ListIssuesByLabel(ctx, label, false)
		return issues, false, "", err
	}
	u := fmt.Sprintf("%s/repos/%s/%s/issues?state=all&labels=%s&sort=updated&direction=desc&per_page=100",
		c.githubAPIBase(), url.PathEscape(c.owner), url.PathEscape(c.repo), url.QueryEscape(label))
	resp, err := c.condGet(ctx, u, prevEtag, "list issues by label")
	if err != nil {
		return nil, false, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotModified {
		return nil, true, resp.Header.Get("ETag"), nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, false, "", fmt.Errorf("list issues by label %q: HTTP %d", label, resp.StatusCode)
	}
	etag := resp.Header.Get("ETag")
	// A multi-page listing means >100 all-state issues carry the label; defer to
	// the proven paginated path for the complete set rather than only page one.
	if linkHasNext(resp.Header.Get("Link")) {
		issues, err := c.ListIssuesByLabel(ctx, label, false)
		return issues, false, etag, err
	}
	var raw []struct {
		Number    int       `json:"number"`
		Title     string    `json:"title"`
		Body      string    `json:"body"`
		State     string    `json:"state"`
		HTMLURL   string    `json:"html_url"`
		UpdatedAt time.Time `json:"updated_at"`
		User      struct {
			Login string `json:"login"`
		} `json:"user"`
		Labels []struct {
			Name string `json:"name"`
		} `json:"labels"`
		PullRequest *struct{} `json:"pull_request"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, false, "", fmt.Errorf("decode issues by label %q: %w", label, err)
	}
	out := make([]forges.Issue, 0, len(raw))
	for _, r := range raw {
		// The GitHub issues endpoint returns pull requests too; the mirror wants
		// issues only (PRs are seeded via the PR-list path).
		if r.PullRequest != nil {
			continue
		}
		labels := make([]forges.Label, 0, len(r.Labels))
		for _, l := range r.Labels {
			labels = append(labels, forges.Label{Name: l.Name})
		}
		out = append(out, forges.Issue{
			Number:    r.Number,
			Title:     r.Title,
			Body:      r.Body,
			State:     r.State,
			Author:    forges.User{Login: r.User.Login},
			HTMLURL:   r.HTMLURL,
			Labels:    labels,
			UpdatedAt: r.UpdatedAt,
		})
	}
	return out, false, etag, nil
}

// linkHasNext reports whether a GitHub Link header advertises a rel="next" page.
func linkHasNext(link string) bool {
	return strings.Contains(link, `rel="next"`)
}

// ListWorkflowRunsConditional is the conditional-request form of
// ListWorkflowRuns. On non-GitHub backends it returns (nil, false, "", nil) so
// the caller falls back to its unconditional in-memory cache logic. On a
// 304 it returns notModified=true and an empty runs slice — the caller is
// expected to serve the previously-cached payload. The returned etag is the
// server's ETag header (empty when absent) and should be persisted by the
// caller for the next call.
func (c *Client) ListWorkflowRunsConditional(ctx context.Context, prevEtag string) ([]WorkflowRun, bool, string, error) {
	if !c.isGitHub() {
		runs, err := c.ListWorkflowRuns(ctx)
		return runs, false, "", err
	}
	u := fmt.Sprintf("%s/repos/%s/%s/actions/runs?per_page=100",
		c.githubAPIBase(), url.PathEscape(c.owner), url.PathEscape(c.repo))
	resp, err := c.condGet(ctx, u, prevEtag, "list workflow runs")
	if err != nil {
		return nil, false, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotModified {
		return nil, true, resp.Header.Get("ETag"), nil
	}
	// A repository with Actions disabled returns 404; treat that as
	// "no workflows" rather than an error so the loop keeps running.
	if resp.StatusCode == http.StatusNotFound {
		return nil, false, "", nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, false, "", fmt.Errorf("list workflow runs: HTTP %d", resp.StatusCode)
	}
	var body struct {
		WorkflowRuns []struct {
			ID           int64  `json:"id"`
			Name         string `json:"name"`
			Conclusion   string `json:"conclusion"`
			HTMLURL      string `json:"html_url"`
			WorkflowID   int64  `json:"workflow_id"`
			RunAttempt   int    `json:"run_attempt"`
			HeadBranch   string `json:"head_branch"`
			Event        string `json:"event"`
			PullRequests []struct {
				Number int `json:"number"`
			} `json:"pull_requests"`
		} `json:"workflow_runs"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, false, "", fmt.Errorf("decode workflow runs: %w", err)
	}
	seen := map[int64]bool{}
	var out []WorkflowRun
	for _, r := range body.WorkflowRuns {
		if seen[r.WorkflowID] {
			continue
		}
		seen[r.WorkflowID] = true
		prNumber := 0
		for _, pr := range r.PullRequests {
			if pr.Number > 0 {
				prNumber = pr.Number
				break
			}
		}
		// HeadBranch/Event must stay in sync with the go-github producer in
		// ListWorkflowRuns: the recovery gate in checkCIWorkflows reads them,
		// and a field populated on only one of the two paths would silently
		// drop the gate whenever the ETag path is taken (issue #1490).
		out = append(out, WorkflowRun{
			WorkflowName: r.Name,
			RunID:        r.ID,
			Conclusion:   r.Conclusion,
			HTMLURL:      r.HTMLURL,
			RunAttempt:   r.RunAttempt,
			PRNumber:     prNumber,
			HeadBranch:   r.HeadBranch,
			Event:        r.Event,
		})
	}
	return out, false, resp.Header.Get("ETag"), nil
}

// ListOpenPRsConditional is the conditional-request form of ListOpenPRs for
// GitHub. Non-GitHub backends fall through to the existing forge.Pulls() path:
// the cross-forge abstraction does not expose ETags, so we keep current
// behaviour rather than re-implement each backend's REST surface here.
func (c *Client) ListOpenPRsConditional(ctx context.Context, prevEtag string) ([]PR, bool, string, error) {
	if c.forgeType != forges.GitHub {
		prs, err := c.ListOpenPRs(ctx)
		return prs, false, "", err
	}
	u := fmt.Sprintf("%s/repos/%s/%s/pulls?state=open&per_page=100",
		c.githubAPIBase(), url.PathEscape(c.owner), url.PathEscape(c.repo))
	resp, err := c.condGet(ctx, u, prevEtag, "list open PRs")
	if err != nil {
		return nil, false, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotModified {
		return nil, true, resp.Header.Get("ETag"), nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, false, "", fmt.Errorf("list open PRs: HTTP %d", resp.StatusCode)
	}
	var body []struct {
		Number int    `json:"number"`
		Title  string `json:"title"`
		State  string `json:"state"`
		Head   struct {
			Ref string `json:"ref"`
			SHA string `json:"sha"`
		} `json:"head"`
		Base struct {
			Ref string `json:"ref"`
		} `json:"base"`
		HTMLURL string `json:"html_url"`
		// User is the PR's author: the loop maps a PR to an issue only when
		// this login is allowlisted (guettli/agentloop#1596).
		User struct {
			Login string `json:"login"`
		} `json:"user"`
		Labels []struct {
			Name string `json:"name"`
		} `json:"labels"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, false, "", fmt.Errorf("decode open PRs: %w", err)
	}
	out := make([]PR, 0, len(body))
	for _, p := range body {
		labels := make([]string, 0, len(p.Labels))
		for _, l := range p.Labels {
			labels = append(labels, l.Name)
		}
		out = append(out, PR{
			Number:  p.Number,
			Head:    p.Head.Ref,
			Base:    p.Base.Ref,
			HeadSHA: p.Head.SHA,
			HTMLURL: p.HTMLURL,
			Author:  p.User.Login,
			Labels:  labels,
		})
	}
	return out, false, resp.Header.Get("ETag"), nil
}

// CheckRepoWriteAccessConditional is the conditional-request form of the
// per-tick write-access preflight. On non-GitHub backends it returns the
// existing unconditional verdict. On a 304 it returns notModified=true so the
// caller replays its previously-cached verdict; on a 200 it parses the
// permissions block and either returns nil (push access) or an
// ErrNoWriteAccess-wrapped error (no access, with the same actionable message
// shape as CheckRepoWriteAccess).
func (c *Client) CheckRepoWriteAccessConditional(ctx context.Context, prevEtag string) (bool, string, error) {
	if c.forgeType != forges.GitHub {
		return false, "", c.CheckRepoWriteAccess(ctx)
	}
	u := fmt.Sprintf("%s/repos/%s/%s",
		c.githubAPIBase(), url.PathEscape(c.owner), url.PathEscape(c.repo))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return false, "", fmt.Errorf("build repo request: %w", err)
	}
	c.applyConditionalHeaders(req, prevEtag)
	resp, err := c.http().Do(req)
	if err != nil {
		return false, "", fmt.Errorf("get repo: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	c.noteTokenExpiryHeader(resp.Header)
	if resp.StatusCode == http.StatusNotModified {
		return true, resp.Header.Get("ETag"), nil
	}
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests {
		return false, "", newHTTPRateLimitError(resp, c.owner+"/"+c.repo)
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return false, "", newHTTPAuthError(resp, c.owner+"/"+c.repo)
	}
	if resp.StatusCode != http.StatusOK {
		return false, "", fmt.Errorf("get repo: HTTP %d", resp.StatusCode)
	}
	var v struct {
		Permissions struct {
			Push  bool `json:"push"`
			Admin bool `json:"admin"`
		} `json:"permissions"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		return false, "", fmt.Errorf("decode repo: %w", err)
	}
	etag := resp.Header.Get("ETag")
	if v.Permissions.Push || v.Permissions.Admin {
		return false, etag, nil
	}
	return false, etag, c.noWriteAccessError(ctx)
}

// noWriteAccessError builds the same ErrNoWriteAccess-wrapped diagnostic
// CheckRepoWriteAccess returns when permissions.push is false. Split out so
// the conditional path reuses the exact actionable message shape.
func (c *Client) noWriteAccessError(ctx context.Context) error {
	login, _ := c.githubAuthenticatedLogin(ctx)
	identity := login
	if identity == "" {
		identity = "the configured token"
	}
	msg := fmt.Sprintf("%s lacks write (push) access to %s/%s — add it as a collaborator with write",
		identity, c.owner, c.repo)
	if invID, ok := c.githubPendingInvitation(ctx); ok {
		msg += fmt.Sprintf("; a pending invitation exists (id %d) — accept it", invID)
	} else {
		msg += " (a pending invitation counts as no access until accepted)"
	}
	return fmt.Errorf("%w: %s", ErrNoWriteAccess, msg)
}

// condGet issues a GET with the per-tick GitHub auth + Accept headers and an
// If-None-Match header derived from prevEtag. resource is the rate-limit
// diagnostic name returned on 403/429 (kept consistent with the existing
// direct REST paths in access.go and tracker.go).
func (c *Client) condGet(ctx context.Context, u, prevEtag, resource string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, fmt.Errorf("build %s request: %w", resource, err)
	}
	c.applyConditionalHeaders(req, prevEtag)
	resp, err := c.http().Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", resource, err)
	}
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests {
		// 403 with a rate-limit reset header is the GitHub primary/secondary
		// limit; surface it through the existing typed error so the per-tick
		// catch can degrade gracefully.
		_ = resp.Body.Close()
		return nil, newHTTPRateLimitError(resp, resource)
	}
	return resp, nil
}

// applyConditionalHeaders stamps the GitHub REST headers (Accept, Authorization,
// optional If-None-Match) every conditional call needs.
func (c *Client) applyConditionalHeaders(req *http.Request, prevEtag string) {
	req.Header.Set("Accept", "application/vnd.github+json")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	if prevEtag != "" {
		req.Header.Set("If-None-Match", prevEtag)
	}
}
