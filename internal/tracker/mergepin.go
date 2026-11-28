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
		return fmt.Errorf("merge PR #%d at %s: %w", number, sha, ErrMergeHeadMoved)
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

// giteaAPIBase is the Gitea/Forgejo REST root for the bound repository.
func (c *Client) giteaAPIBase() string {
	if c.apiBase != "" {
		return c.apiBase
	}
	return "https://" + c.domain + "/api/v1"
}
