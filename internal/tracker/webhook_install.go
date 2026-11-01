package tracker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	forges "github.com/git-pkgs/forge"

	"github.com/guettli/agentloop/internal/auth"
	"github.com/guettli/agentloop/internal/redact"
)

// webhookEventsGitHub is the GitHub event set agentloop's webhook receiver
// classifies (see internal/webhook.relevantEvents). We deliberately subscribe
// to only ONE aggregated CI signal — check_suite (GitHub-only) — plus the
// legacy commit "status" event, and NOT check_run or workflow_run (issue #616):
// all four report the same head-SHA CI state, check_run fires once per job per
// state transition (a firehose on active repos), and a webhook only triggers a
// tick that re-reads the real CI status anyway. Dropping the redundant families
// cut the bulk of webhook-driven tick wakes that were exhausting the REST quota.
//
// pull_request_review and pull_request_review_comment wake the PR-feedback
// poll when a reviewer submits a review or an inline comment, neither of which
// is an issue_comment (issue #1432).
var webhookEventsGitHub = []string{
	"issues", "issue_comment", "pull_request", "pull_request_review", "pull_request_review_comment",
	"check_suite", "status",
}

// pushEvent is appended to either base set when the loop enables
// repo-triggered jobs (issue #1224). It is opt-in for the same reason #616
// dropped check_run: a push firehose on an active repo is delivery volume
// nobody else can use. A loop without the feature never subscribes to it, so
// the quota profile of every existing loop is unchanged.
const pushEvent = "push"

// webhookEventsFor returns the event set to register for one loop. includePush
// comes from the loop's RepoTriggeredJobs flag. The base slices are package
// state, so this always returns a fresh slice rather than appending to them.
func webhookEventsFor(base []string, includePush bool) []string {
	out := make([]string, len(base), len(base)+1)
	copy(out, base)
	if includePush {
		out = append(out, pushEvent)
	}
	return out
}

// webhookEventsGitea is the Gitea/Forgejo event set. The CI-specific GitHub
// events do not exist there; "status" carries commit-status changes.
var webhookEventsGitea = []string{
	"issues", "issue_comment", "pull_request", "pull_request_sync", "status",
}

// EnsureWebhook makes the forge for repoURL deliver webhooks to deliveryURL,
// signed with secret. It is idempotent: an existing hook with the same delivery
// URL is updated (events + secret) rather than duplicated. Supported on GitHub
// (incl. Enterprise) and Gitea/Forgejo; GitLab and unknown forges return a
// non-nil error the caller can log without aborting startup.
//
// It re-resolves the API token the same way tracker.New does, so the daemon can
// call it without holding a *Client.
// includePush asks the forge to deliver push events too. Pass the loop's
// RepoTriggeredJobs flag: repo-triggered jobs key off file content, which only
// changes on a push, and no other lane has any use for one (issue #1224).
func EnsureWebhook(ctx context.Context, repoURL, deliveryURL, secret string, includePush bool) error {
	if secret == "" {
		return fmt.Errorf("ensure webhook: empty secret (set the webhook secret before installing)")
	}
	domain, owner, repo, err := forges.ParseRepoURL(repoURL)
	if err != nil {
		return fmt.Errorf("ensure webhook: parse %q: %w", redact.URLCredentials(repoURL), err)
	}
	// Installing a hook is a privileged operation, so prefer the project-admin
	// token (issue #313); auth falls back to the regular token when no admin
	// token is configured.
	token := auth.AdminTokenForDomain(domain)
	if token == "" {
		return fmt.Errorf("ensure webhook: no forge admin token for %s", domain)
	}
	forgeType, _ := forges.DetectForgeType(ctx, domain)

	switch forgeType {
	case forges.GitHub:
		err = ensureWebhookGitHubLike(ctx, githubAPIBase(domain), "Bearer "+token, owner, repo, deliveryURL, secret, webhookEventsFor(webhookEventsGitHub, includePush), "web")
		return hookScopeHint(err, "the GitHub token needs the 'admin:repo_hook' scope (classic PAT) or 'Webhooks: read & write' repo permission (fine-grained)")
	case forges.Gitea, forges.Forgejo:
		// Codeberg is detected as Forgejo (X-Forgejo-Version); it shares Gitea's
		// /api/v1 hooks API, so handle both the same way.
		err = ensureWebhookGitHubLike(ctx, "https://"+domain+"/api/v1", "token "+token, owner, repo, deliveryURL, secret, webhookEventsFor(webhookEventsGitea, includePush), "gitea")
		return hookScopeHint(err, "the Gitea/Forgejo token's user must be a repo owner/admin and the token needs the 'write:repository' scope")
	default:
		return fmt.Errorf("ensure webhook: forge type %v (%s) not supported for auto-install; configure the hook manually", forgeType, domain)
	}
}

// RemoveWebhook uninstalls the forge hook whose delivery URL matches
// deliveryURL. It is best-effort and idempotent: a missing hook is not an
// error, and unsupported forges are surfaced as a plain error the caller can
// log without aborting the decommission flow (matches EnsureWebhook's shape).
//
// It re-resolves the API token the same way EnsureWebhook does, so the daemon
// can call it without holding a *Client.
func RemoveWebhook(ctx context.Context, repoURL, deliveryURL string) error {
	domain, owner, repo, err := forges.ParseRepoURL(repoURL)
	if err != nil {
		return fmt.Errorf("remove webhook: parse %q: %w", redact.URLCredentials(repoURL), err)
	}
	// Deleting a hook is a privileged operation, so prefer the project-admin
	// token (issue #313); auth falls back to the regular token when no admin
	// token is configured.
	token := auth.AdminTokenForDomain(domain)
	if token == "" {
		return fmt.Errorf("remove webhook: no forge admin token for %s", domain)
	}
	forgeType, _ := forges.DetectForgeType(ctx, domain)

	switch forgeType {
	case forges.GitHub:
		err = removeWebhookGitHubLike(ctx, githubAPIBase(domain), "Bearer "+token, owner, repo, deliveryURL)
		return hookScopeHint(err, "the GitHub token needs the 'admin:repo_hook' scope (classic PAT) or 'Webhooks: read & write' repo permission (fine-grained)")
	case forges.Gitea, forges.Forgejo:
		err = removeWebhookGitHubLike(ctx, "https://"+domain+"/api/v1", "token "+token, owner, repo, deliveryURL)
		return hookScopeHint(err, "the Gitea/Forgejo token's user must be a repo owner/admin and the token needs the 'write:repository' scope")
	default:
		return fmt.Errorf("remove webhook: forge type %v (%s) not supported for auto-uninstall; remove the hook manually", forgeType, domain)
	}
}

// removeWebhookGitHubLike implements the list-then-delete flow against the
// GitHub-compatible hooks API. A missing hook is a no-op.
func removeWebhookGitHubLike(ctx context.Context, apiBase, authz, owner, repo, deliveryURL string) error {
	base := fmt.Sprintf("%s/repos/%s/%s/hooks", apiBase, url.PathEscape(owner), url.PathEscape(repo))
	existing, err := listHooks(ctx, base, authz)
	if err != nil {
		return err
	}
	for _, e := range existing {
		if e.Config.URL == deliveryURL {
			return deleteHook(ctx, fmt.Sprintf("%s/%d", base, e.ID), authz)
		}
	}
	return nil
}

func deleteHook(ctx context.Context, hookURL, authz string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, hookURL, nil)
	if err != nil {
		return err
	}
	if _, _, err := doHookReq(req, authz, nil); err != nil {
		return fmt.Errorf("remove webhook: delete: %w", err)
	}
	return nil
}

// hookScopeHint appends a permission hint to a 403/404 hook error, the usual
// symptom of a token without webhook-admin rights.
func hookScopeHint(err error, hint string) error {
	if err == nil {
		return nil
	}
	if msg := err.Error(); strings.Contains(msg, "HTTP 403") || strings.Contains(msg, "HTTP 404") {
		return fmt.Errorf("%w — likely a permissions problem: %s", err, hint)
	}
	return err
}

func githubAPIBase(domain string) string {
	if domain == "github.com" {
		return "https://api.github.com"
	}
	return "https://" + domain + "/api/v3"
}

// hook is the slice of a forge hook object we read/write. GitHub and
// Gitea/Forgejo share this shape; only the "type"/"name" field and event names
// differ (handled by the caller).
type hook struct {
	ID     int64    `json:"id,omitempty"`
	Type   string   `json:"type,omitempty"` // Gitea/Forgejo
	Name   string   `json:"name,omitempty"` // GitHub ("web")
	Active bool     `json:"active"`
	Events []string `json:"events"`
	Config struct {
		URL         string `json:"url"`
		ContentType string `json:"content_type"`
		Secret      string `json:"secret,omitempty"`
	} `json:"config"`
}

// ensureWebhookGitHubLike implements the create-or-update flow against the
// GitHub-compatible hooks API used by GitHub and Gitea/Forgejo. kind is the
// hook-type field: "web" for GitHub (sent as name), "gitea" for Gitea/Forgejo
// (sent as type).
func ensureWebhookGitHubLike(ctx context.Context, apiBase, authz, owner, repo, deliveryURL, secret string, events []string, kind string) error {
	base := fmt.Sprintf("%s/repos/%s/%s/hooks", apiBase, url.PathEscape(owner), url.PathEscape(repo))

	existing, err := listHooks(ctx, base, authz)
	if err != nil {
		return err
	}

	var h hook
	if kind == "web" {
		h.Name = "web"
	} else {
		h.Type = kind
	}
	h.Active = true
	h.Events = events
	h.Config.URL = deliveryURL
	h.Config.ContentType = "json"
	h.Config.Secret = secret

	for _, e := range existing {
		if e.Config.URL == deliveryURL {
			return patchHook(ctx, fmt.Sprintf("%s/%d", base, e.ID), authz, h)
		}
	}
	return createHook(ctx, base, authz, h)
}

func listHooks(ctx context.Context, base, authz string) ([]hook, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"?limit=100&per_page=100", nil)
	if err != nil {
		return nil, err
	}
	body, _, err := doHookReq(req, authz, nil)
	if err != nil {
		return nil, err
	}
	var hooks []hook
	if err := json.Unmarshal(body, &hooks); err != nil {
		return nil, fmt.Errorf("ensure webhook: decode hook list: %w", err)
	}
	return hooks, nil
}

func createHook(ctx context.Context, base, authz string, h hook) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base, nil)
	if err != nil {
		return err
	}
	if _, _, err := doHookReq(req, authz, h); err != nil {
		return fmt.Errorf("ensure webhook: create: %w", err)
	}
	return nil
}

func patchHook(ctx context.Context, hookURL, authz string, h hook) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, hookURL, nil)
	if err != nil {
		return err
	}
	if _, _, err := doHookReq(req, authz, h); err != nil {
		return fmt.Errorf("ensure webhook: update: %w", err)
	}
	return nil
}

// doHookReq sends req with the auth header and optional JSON body, returning
// the response body. A non-2xx status is an error (with the body for context).
func doHookReq(req *http.Request, authz string, jsonBody any) ([]byte, int, error) {
	if jsonBody != nil {
		buf, err := json.Marshal(jsonBody)
		if err != nil {
			return nil, 0, err
		}
		req.Body = io.NopCloser(bytes.NewReader(buf))
		req.ContentLength = int64(len(buf))
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", authz)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, resp.StatusCode, fmt.Errorf("HTTP %d: %s", resp.StatusCode, string(body))
	}
	return body, resp.StatusCode, nil
}
