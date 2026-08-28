package tracker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	forges "github.com/git-pkgs/forge"
	gogithub "github.com/google/go-github/v82/github"
)

// ErrUpdateBranchUnsupported is returned by UpdatePRBranch on forges that do
// not expose a forge-side "update branch with base" endpoint. The auto-merge
// flow treats it (like any UpdatePRBranch failure) as "fall back to resuming
// the agent to merge the base branch in" (issue #970).
var ErrUpdateBranchUnsupported = errors.New("update-branch not supported by this forge")

// UpdatePRBranch updates the PR's head branch with the latest base branch —
// the forge-side equivalent of the "Update branch" button. On GitHub it issues
// PUT /repos/{owner}/{repo}/pulls/{n}/update-branch, which merges the base HEAD
// into the PR branch and returns 202 Accepted while the update runs in the
// background. The auto-merge flow calls it when a PR is BEHIND its base so a
// strict required-status-checks ruleset re-runs the check on the merged state
// instead of rejecting the merge forever (issue #970).
//
// Other forge backends do not expose an equivalent endpoint, so this returns
// ErrUpdateBranchUnsupported there; the caller falls back to resuming the
// agent to merge the base in. A 403/429 degrades to a rate-limit error so the
// caller can wait a tick instead of failing.
func (c *Client) UpdatePRBranch(ctx context.Context, number int) error {
	if c.forgeType != forges.GitHub {
		return ErrUpdateBranchUnsupported
	}
	u := fmt.Sprintf("%s/repos/%s/%s/pulls/%d/update-branch",
		c.githubAPIBase(), url.PathEscape(c.owner), url.PathEscape(c.repo), number)
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, u, nil)
	if err != nil {
		return fmt.Errorf("build update-branch request: %w", err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http().Do(req)
	if err != nil {
		return fmt.Errorf("update-branch PR #%d: %w", number, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests {
		return newHTTPRateLimitError(resp, fmt.Sprintf("update-branch PR #%d", number))
	}
	// GitHub returns 202 Accepted on success; the update runs asynchronously.
	if resp.StatusCode == http.StatusAccepted || resp.StatusCode == http.StatusOK {
		return nil
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	return fmt.Errorf("update-branch PR #%d: HTTP %d: %s", number, resp.StatusCode, strings.TrimSpace(string(body)))
}

// IsMergeRuleViolation reports whether err is a forge "405 rule violation" (or
// equivalent 405 Method Not Allowed) returned by MergePR when a branch
// protection ruleset refuses the merge — e.g. a strict required-status-checks
// policy demanding the check pass on the merged state, or a required review
// that has not landed. Such a state does not change on its own, so the
// auto-merge flow treats it as terminal-for-now (hand off to a human) rather
// than a retryable error that re-fires the same failing merge every tick
// (issue #970).
func IsMergeRuleViolation(err error) bool {
	if err == nil {
		return false
	}
	var ghErr *gogithub.ErrorResponse
	if errors.As(err, &ghErr) && ghErr.Response != nil {
		return ghErr.Response.StatusCode == http.StatusMethodNotAllowed
	}
	var httpErr *forges.HTTPError
	if errors.As(err, &httpErr) {
		return httpErr.StatusCode == http.StatusMethodNotAllowed
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "405") &&
		(strings.Contains(msg, "rule violation") || strings.Contains(msg, "method not allowed"))
}

// isRefAlreadyGone reports whether err is GitHub's "422 Reference does not
// exist" returned when deleting a branch/ref that is already gone — the delete
// is a no-op whose post-condition ("branch is gone") already holds. GitHub's
// git-refs API answers DELETE .../git/refs/heads/<branch> with 422 instead of
// 404 when the ref was already removed (e.g. by delete-branch-on-merge or the
// orphan-PR reaper), so DeleteBranch folds it into forges.ErrNotFound (#1236).
//
// The match is deliberately strict: it requires both the 422 status and the
// "reference does not exist" message so unrelated 422s (validation failures,
// protected-ref refusals) are not silently swallowed.
func isRefAlreadyGone(err error) bool {
	if err == nil {
		return false
	}
	const refGone = "reference does not exist"
	var ghErr *gogithub.ErrorResponse
	if errors.As(err, &ghErr) && ghErr.Response != nil &&
		ghErr.Response.StatusCode == http.StatusUnprocessableEntity &&
		strings.Contains(strings.ToLower(ghErr.Message), refGone) {
		return true
	}
	// forges.HTTPError.Error() drops the response body, so match the 422 status
	// against the message carried in Body directly.
	var httpErr *forges.HTTPError
	if errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusUnprocessableEntity &&
		strings.Contains(strings.ToLower(httpErr.Body), refGone) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, refGone) &&
		(strings.Contains(msg, "422") || strings.Contains(msg, "unprocessable"))
}
