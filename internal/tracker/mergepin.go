package tracker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	forges "github.com/git-pkgs/forge"
)

// ErrMergeHeadMoved is returned by MergePR when a merge pinned to a head SHA
// was refused because the PR head is no longer that commit. It is not a
// failure: the caller re-evaluates the PR (CI, review approval) on its next
// tick against the new head (guettli/agentloop#1596).
var ErrMergeHeadMoved = errors.New("pull request head moved since the merge decision")

// mergePRAtSHA presses Merge with the expected head commit, which the forge
// library's MergePROpts cannot carry, so the request is made directly:
//   - GitHub: PUT /repos/{o}/{r}/pulls/{n}/merge {"merge_method", "sha"};
//     a moved head answers 409.
//   - Gitea/Forgejo: POST /repos/{o}/{r}/pulls/{n}/merge {"Do",
//     "head_commit_id"}; a moved head answers 409 ("head out of date").
//
// A 405 (branch protection refused the merge) is returned as a
// *forges.HTTPError so IsMergeRuleViolation still recognises it.
func (c *Client) mergePRAtSHA(ctx context.Context, number int, method, sha string) error {
	var (
		u    string
		verb string
		body map[string]string
		auth string
	)
	if c.forgeType == forges.GitHub {
		u = fmt.Sprintf("%s/repos/%s/%s/pulls/%d/merge",
			c.githubAPIBase(), url.PathEscape(c.owner), url.PathEscape(c.repo), number)
		verb = http.MethodPut
		body = map[string]string{"sha": sha}
		if method != "" {
			body["merge_method"] = method
		}
		auth = "Bearer "
	} else {
		u = fmt.Sprintf("%s/repos/%s/%s/pulls/%d/merge",
			c.giteaAPIBase(), url.PathEscape(c.owner), url.PathEscape(c.repo), number)
		verb = http.MethodPost
		if method == "" {
			method = "merge"
		}
		body = map[string]string{"Do": method, "head_commit_id": sha}
		auth = "token "
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("encode merge request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, verb, u, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("build merge request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if c.forgeType == forges.GitHub {
		req.Header.Set("Accept", "application/vnd.github+json")
	} else {
		req.Header.Set("Accept", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", auth+c.token)
	}
	resp, err := c.http().Do(req)
	if err != nil {
		return fmt.Errorf("merge PR #%d: %w", number, err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusOK, http.StatusNoContent:
		return nil
	case http.StatusConflict:
		// 409 is also how Gitea/Forgejo answer a merge or rebase conflict,
		// so a 409 alone does not prove the head moved: ask the forge. Only
		// a head that really differs from sha is ErrMergeHeadMoved; anything
		// else (including a failed lookup) surfaces the forge's error.
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		conflict := &forges.HTTPError{StatusCode: resp.StatusCode, URL: u, Body: strings.TrimSpace(string(msg))}
		head, herr := c.prHeadSHA(ctx, number)
		if herr == nil && head != "" && head != sha {
			return fmt.Errorf("merge PR #%d at %s (head is now %s): %w", number, sha, head, ErrMergeHeadMoved)
		}
		return conflict
	case http.StatusTooManyRequests:
		return newHTTPRateLimitError(resp, fmt.Sprintf("merge PR #%d", number))
	case http.StatusForbidden:
		// A 403 is a rate limit only when the forge says so; otherwise it is
		// a permission refusal and must surface as such.
		if resp.Header.Get("X-RateLimit-Remaining") == "0" || resp.Header.Get("Retry-After") != "" {
			return newHTTPRateLimitError(resp, fmt.Sprintf("merge PR #%d", number))
		}
	}
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	return &forges.HTTPError{
		StatusCode: resp.StatusCode,
		URL:        u,
		Body:       strings.TrimSpace(string(msg)),
	}
}

// prHeadSHA reads PR number's current head commit from the PR itself
// (head.sha, the same field on GitHub and Gitea/Forgejo). It deliberately does
// not go through branchSHA: a fork PR's head branch does not live in the base
// repository.
func (c *Client) prHeadSHA(ctx context.Context, number int) (string, error) {
	base, auth, accept := c.giteaAPIBase(), "token ", "application/json"
	if c.forgeType == forges.GitHub {
		base, auth, accept = c.githubAPIBase(), "Bearer ", "application/vnd.github+json"
	}
	u := fmt.Sprintf("%s/repos/%s/%s/pulls/%d", base, url.PathEscape(c.owner), url.PathEscape(c.repo), number)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", fmt.Errorf("build PR request: %w", err)
	}
	req.Header.Set("Accept", accept)
	if c.token != "" {
		req.Header.Set("Authorization", auth+c.token)
	}
	resp, err := c.http().Do(req)
	if err != nil {
		return "", fmt.Errorf("get PR #%d: %w", number, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("get PR #%d: HTTP %d", number, resp.StatusCode)
	}
	var v struct {
		Head struct {
			SHA string `json:"sha"`
		} `json:"head"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		return "", fmt.Errorf("decode PR #%d: %w", number, err)
	}
	return v.Head.SHA, nil
}

// giteaAPIBase is the Gitea/Forgejo REST root for the bound repository.
func (c *Client) giteaAPIBase() string {
	if c.apiBase != "" {
		return c.apiBase
	}
	return "https://" + c.domain + "/api/v1"
}
