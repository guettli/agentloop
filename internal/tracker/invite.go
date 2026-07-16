package tracker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"

	forges "github.com/git-pkgs/forge"
)

// InviteBotAsCollaborator adds the bot identity (whichever forge login this
// Client's token authenticates as) to the bound repository as a
// push-permission collaborator, using userToken to issue the PUT and this
// Client's own token to PATCH-accept the resulting invitation. It exists so
// onboarding a fresh repo does not require the operator to manually add the
// bot as a collaborator before the loop can run (issue #883).
//
// Only implemented for GitHub — Gitea/Forgejo and GitLab return a plain error
// the caller can surface, since their collaborator APIs and invitation
// semantics differ enough that a shared implementation would obscure the
// intent.
//
// A pre-existing collaborator (GitHub returns 204 on the invite call) is
// treated as success and the accept step is skipped. A freshly-created
// invitation is looked up on the bot's /user/repository_invitations feed and
// PATCHed to accept, so the bot ends up with actual write access rather than
// a pending invite the operator has to click through.
func (c *Client) InviteBotAsCollaborator(ctx context.Context, userToken string) error {
	if c.forgeType != forges.GitHub {
		return fmt.Errorf("invite bot: forge type %v (%s) not supported for auto-invite; add the bot as a collaborator with write manually",
			c.forgeType, c.domain)
	}
	if userToken == "" {
		return fmt.Errorf("invite bot: empty user token")
	}
	if c.token == "" {
		return fmt.Errorf("invite bot: bot token is empty")
	}
	botLogin, err := c.githubAuthenticatedLogin(ctx)
	if err != nil {
		return fmt.Errorf("invite bot: resolve bot login: %w", err)
	}
	if botLogin == "" {
		return fmt.Errorf("invite bot: bot forge login is empty")
	}
	added, err := c.inviteGitHubCollaborator(ctx, userToken, botLogin)
	if err != nil {
		return err
	}
	if added {
		// GitHub returned 204 — the bot was already a direct collaborator
		// (e.g. via org membership). No invitation to accept.
		return nil
	}
	return c.acceptGitHubInvitation(ctx)
}

// inviteGitHubCollaborator PUTs the invite using userToken. Returns
// (already-added=true, nil) on the 204 branch (GitHub reports "already a
// collaborator" that way), and (false, nil) on a fresh 201 invitation. Any
// other non-2xx is an error.
func (c *Client) inviteGitHubCollaborator(ctx context.Context, userToken, login string) (bool, error) {
	u := fmt.Sprintf("%s/repos/%s/%s/collaborators/%s",
		c.githubAPIBase(), url.PathEscape(c.owner), url.PathEscape(c.repo), url.PathEscape(login))
	body := map[string]string{"permission": "push"}
	buf, err := json.Marshal(body)
	if err != nil {
		return false, fmt.Errorf("invite bot: encode body: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, u, bytes.NewReader(buf))
	if err != nil {
		return false, fmt.Errorf("invite bot: build request: %w", err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+userToken)
	resp, err := c.http().Do(req)
	if err != nil {
		return false, fmt.Errorf("invite bot: PUT collaborator: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNoContent {
		return true, nil
	}
	if resp.StatusCode == http.StatusCreated || resp.StatusCode == http.StatusOK {
		return false, nil
	}
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	return false, fmt.Errorf("invite bot: PUT collaborator: HTTP %d: %s",
		resp.StatusCode, string(respBody))
}

// acceptGitHubInvitation looks up the pending invitation for the bound
// repository on the bot's /user/repository_invitations feed and PATCHes it
// to accept. No visible invitation after the invite call is treated as a
// real error — the caller reports the "auto-invite via user token" leg as
// failed, and the operator can accept the invite themselves.
func (c *Client) acceptGitHubInvitation(ctx context.Context) error {
	invID, ok := c.githubPendingInvitation(ctx)
	if !ok {
		return fmt.Errorf("invite bot: no pending invitation found for %s/%s on the bot account after the invite call — the invite may need to be accepted manually",
			c.owner, c.repo)
	}
	u := fmt.Sprintf("%s/user/repository_invitations/%d", c.githubAPIBase(), invID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, u, nil)
	if err != nil {
		return fmt.Errorf("invite bot: build accept request: %w", err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+c.token)
	resp, err := c.http().Do(req)
	if err != nil {
		return fmt.Errorf("invite bot: PATCH invitation: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNoContent {
		return nil
	}
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	return fmt.Errorf("invite bot: PATCH invitation %d: HTTP %d: %s",
		invID, resp.StatusCode, string(respBody))
}
