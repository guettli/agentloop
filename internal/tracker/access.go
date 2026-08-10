package tracker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"

	forges "github.com/git-pkgs/forge"
)

// ErrNoWriteAccess is returned by Tracker.CheckRepoWriteAccess when the
// authenticated identity lacks write (push) permission on the bound
// repository. Callers (the loop tick) detect it with errors.Is and skip the
// rest of the tick, surfacing the wrapped message once per backstop window
// instead of failing every write deeper down with a misleading "not found"
// (issue #468).
var ErrNoWriteAccess = errors.New("forge identity lacks write access to the repository")

// CheckRepoWriteAccess probes the bound repository for the authenticated
// identity's push permission. It returns nil when push access is present (or
// when the check is not implemented for the bound forge type, so existing
// non-GitHub deployments are unaffected). It returns an ErrNoWriteAccess-wrapped
// error when the identity can only read — including a hint about a pending
// collaborator invitation when one is present, since GitHub treats an
// unaccepted invitation as no access at all and that state is easy to miss.
func (c *Client) CheckRepoWriteAccess(ctx context.Context) error {
	if c.forgeType != forges.GitHub {
		return nil
	}
	push, err := c.githubRepoPush(ctx)
	if err != nil {
		return err
	}
	if push {
		return nil
	}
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

// githubRepoPush reads permissions.push from GET /repos/{owner}/{repo}. The
// forge library's Repository type does not carry the permissions block, so the
// call drops below the abstraction. Any non-2xx (other than 404/403, treated
// as "we cannot tell — let the deeper write path produce the real error")
// returns nil so the loop is not blocked by a transient outage.
func (c *Client) githubRepoPush(ctx context.Context) (bool, error) {
	u := fmt.Sprintf("%s/repos/%s/%s",
		c.githubAPIBase(), url.PathEscape(c.owner), url.PathEscape(c.repo))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return false, fmt.Errorf("build repo request: %w", err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http().Do(req)
	if err != nil {
		return false, fmt.Errorf("get repo: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	c.noteTokenExpiryHeader(resp.Header)
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests {
		return false, newHTTPRateLimitError(resp, c.owner+"/"+c.repo)
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return false, newHTTPAuthError(resp, c.owner+"/"+c.repo)
	}
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("get repo: HTTP %d", resp.StatusCode)
	}
	var v struct {
		Permissions struct {
			Push  bool `json:"push"`
			Admin bool `json:"admin"`
		} `json:"permissions"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		return false, fmt.Errorf("decode repo: %w", err)
	}
	return v.Permissions.Push || v.Permissions.Admin, nil
}

// AuthenticatedLogin exposes the token identity to callers outside this
// package. Non-GitHub backends return ("", nil) — the daemon's
// self-authored-issues suppression then falls through to the normal
// reconcile, which is the safe direction (issue #630).
func (c *Client) AuthenticatedLogin(ctx context.Context) (string, error) {
	if c.forgeType != forges.GitHub {
		return "", nil
	}
	return c.githubAuthenticatedLogin(ctx)
}

// githubAuthenticatedLogin reads GET /user.login so the access error names the
// actual bot account. A failure is non-fatal: the caller falls back to a
// generic identifier so the loop never blocks on the lookup itself.
func (c *Client) githubAuthenticatedLogin(ctx context.Context) (string, error) {
	u := c.githubAPIBase() + "/user"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http().Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	c.noteTokenExpiryHeader(resp.Header)
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("get user: HTTP %d", resp.StatusCode)
	}
	var v struct {
		Login string `json:"login"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		return "", err
	}
	return v.Login, nil
}

// wrapWriteNotFound annotates a write-path error that came back as
// forges.ErrNotFound with a hint that the token most likely lacks write
// permission. GitHub returns 404 instead of 403 on write endpoints when the
// caller can read but not push, so the bare "not found" misleadingly points
// at a missing resource and historically cost real debugging time (issue
// #468). Non-NotFound errors are returned unchanged.
func wrapWriteNotFound(err error, what string) error {
	if err == nil || !errors.Is(err, forges.ErrNotFound) {
		return err
	}
	return fmt.Errorf("%s: %w (a 404 on a write usually means the token lacks write permission, not a missing resource)",
		what, err)
}

// githubPendingInvitation looks for an unaccepted collaborator invitation for
// the bound repository on the authenticated user. GitHub returns 404 instead
// of 403 on writes when the invitation has not been accepted yet, so the loop
// otherwise sees the same misleading "not found" indefinitely (issue #468).
// Returns (id, true) on a match; (0, false) on no match or any lookup failure.
func (c *Client) githubPendingInvitation(ctx context.Context) (int64, bool) {
	u := c.githubAPIBase() + "/user/repository_invitations"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, false
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http().Do(req)
	if err != nil {
		return 0, false
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return 0, false
	}
	var invs []struct {
		ID         int64 `json:"id"`
		Repository struct {
			FullName string `json:"full_name"`
		} `json:"repository"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&invs); err != nil {
		return 0, false
	}
	full := c.owner + "/" + c.repo
	for _, inv := range invs {
		if inv.Repository.FullName == full {
			return inv.ID, true
		}
	}
	return 0, false
}
