package tracker

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"

	forges "github.com/git-pkgs/forge"
)

// AncestryChecker is an optional Tracker capability: it reports whether commit
// ancestor is reachable from commit head. The review gate uses it before
// carrying an approval over to a head the loop itself advanced (a forge-side
// branch update): the new head must still contain the reviewed commit
// (guettli/agentloop#1596). A Tracker without it never re-binds.
type AncestryChecker interface {
	IsAncestor(ctx context.Context, ancestor, head string) (bool, error)
}

// IsAncestor implements AncestryChecker with the forge's compare API:
//   - GitHub: compare ancestor...head; "ahead" or "identical" means head
//     contains ancestor ("behind"/"diverged" means it does not).
//   - Gitea/Forgejo: compare head...ancestor lists the commits in ancestor
//     that head lacks; none means ancestor is reachable from head.
//
// Other forges answer false: the caller then holds the PR for a human.
func (c *Client) IsAncestor(ctx context.Context, ancestor, head string) (bool, error) {
	if ancestor == head {
		return true, nil
	}
	var u, auth, accept string
	switch c.forgeType {
	case forges.GitHub:
		u = fmt.Sprintf("%s/repos/%s/%s/compare/%s...%s?per_page=1",
			c.githubAPIBase(), url.PathEscape(c.owner), url.PathEscape(c.repo),
			url.PathEscape(ancestor), url.PathEscape(head))
		auth, accept = "Bearer ", "application/vnd.github+json"
	case forges.Gitea, forges.Forgejo:
		u = fmt.Sprintf("%s/repos/%s/%s/compare/%s...%s",
			c.giteaAPIBase(), url.PathEscape(c.owner), url.PathEscape(c.repo),
			url.PathEscape(head), url.PathEscape(ancestor))
		auth, accept = "token ", "application/json"
	default:
		return false, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return false, fmt.Errorf("build compare request: %w", err)
	}
	req.Header.Set("Accept", accept)
	if c.token != "" {
		req.Header.Set("Authorization", auth+c.token)
	}
	resp, err := c.http().Do(req)
	if err != nil {
		return false, fmt.Errorf("compare %s...%s: %w", ancestor, head, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests {
		return false, newHTTPRateLimitError(resp, "compare commits")
	}
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("compare %s...%s: HTTP %d", ancestor, head, resp.StatusCode)
	}
	var v struct {
		Status       string `json:"status"`        // GitHub
		TotalCommits *int   `json:"total_commits"` // GitHub and Gitea
	}
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		return false, fmt.Errorf("decode compare: %w", err)
	}
	if c.forgeType == forges.GitHub {
		return v.Status == "ahead" || v.Status == "identical", nil
	}
	return v.TotalCommits != nil && *v.TotalCommits == 0, nil
}

// IsAncestor forwards to the wrapped tracker when it implements
// AncestryChecker; it is never cached (it backs a rare, decision-critical
// check).
func (c *CachedClient) IsAncestor(ctx context.Context, ancestor, head string) (bool, error) {
	ac, ok := c.under.(AncestryChecker)
	if !ok {
		return false, nil
	}
	return ac.IsAncestor(ctx, ancestor, head)
}
