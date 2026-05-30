// Package tracker wraps github.com/git-pkgs/forge with the small set of
// issue-tracker operations agentloop needs: list issues by label, ensure a
// label exists, set an issue's labels, and post a comment.
//
// It binds a single repository (owner/repo) detected from the repo URL and
// routes every call to the matching forge backend
// (GitHub/GitLab/Gitea/Forgejo).
package tracker

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	forges "github.com/git-pkgs/forge"
	gtforge "github.com/git-pkgs/forge/gitea"
	ghforge "github.com/git-pkgs/forge/github"
	glforge "github.com/git-pkgs/forge/gitlab"

	"github.com/guettli/agentloop/internal/auth"
)

// labelColor is used when agentloop creates a missing label.
const labelColor = "ededed"

// Tracker is the issue-tracker surface used by agentloop. It is an interface so
// the loop logic can be tested with a fake.
type Tracker interface {
	// ListIssuesByLabel returns issues carrying label. When openOnly is true
	// only open issues are returned.
	ListIssuesByLabel(ctx context.Context, label string, openOnly bool) ([]forges.Issue, error)

	// GetIssue returns a single issue by number. It returns forges.ErrNotFound
	// when the issue does not exist (e.g. it was deleted).
	GetIssue(ctx context.Context, number int) (forges.Issue, error)

	// EnsureLabel creates label if it does not already exist.
	EnsureLabel(ctx context.Context, name string) error

	// SetLabels replaces the issue's full label set with labels.
	SetLabels(ctx context.Context, number int, labels []string) error

	// CreateComment posts a comment on the issue.
	CreateComment(ctx context.Context, number int, body string) error
}

// builders is the canonical forge backend wiring (matches forge's own).
//
// RegisterDomain calls each builder with baseURL = "https://" + domain. For
// public github.com that base must NOT be used: go-github treats any non-empty
// base as a GitHub Enterprise host and rewrites requests to
// "https://github.com/api/v3/...", which is not the public API
// ("https://api.github.com/..."). The wrong endpoint makes every call look like
// a 404 (GetLabel) or 422 (CreateLabel, mapped to "label already exists"). So we
// special-case the public host to ghforge.New (default api.github.com base) and
// only use NewWithBase for real Enterprise hosts. GitLab/Gitea already take a
// baseURL and handle their public hosts correctly.
var builders = forges.ForgeBuilders{
	GitHub: func(baseURL, token string, hc *http.Client) forges.Forge {
		if baseURL == "https://github.com" {
			return ghforge.New(token, hc)
		}
		return ghforge.NewWithBase(baseURL, token, hc)
	},
	GitLab: glforge.New,
	Gitea:  gtforge.New,
}

// Client is a Tracker bound to one repository.
type Client struct {
	f     forges.Forge
	owner string
	repo  string
}

var _ Tracker = (*Client)(nil)

// New detects the forge for repoURL, resolves an API token the way the forge
// CLI does (see internal/auth), and returns a Client bound to the repository.
func New(ctx context.Context, repoURL string) (*Client, error) {
	domain, owner, repo, err := forges.ParseRepoURL(repoURL)
	if err != nil {
		return nil, err
	}
	token := auth.TokenForDomain(domain)
	if token == "" {
		return nil, fmt.Errorf("no forge token for %s: set GITHUB_TOKEN/GITLAB_TOKEN/... or FORGE_TOKEN, or add it to forge's config", domain)
	}
	fc := forges.NewClient()
	if err := fc.RegisterDomain(ctx, domain, token, builders); err != nil {
		return nil, err
	}
	f, err := fc.ForgeFor(domain)
	if err != nil {
		return nil, err
	}
	return &Client{f: f, owner: owner, repo: repo}, nil
}

// Repo returns the bound owner and repository name.
func (c *Client) Repo() (owner, repo string) { return c.owner, c.repo }

func (c *Client) ListIssuesByLabel(ctx context.Context, label string, openOnly bool) ([]forges.Issue, error) {
	state := "all"
	if openOnly {
		state = "open"
	}
	return c.f.Issues().List(ctx, c.owner, c.repo, forges.ListIssueOpts{
		State:  state,
		Labels: []string{label},
	})
}

func (c *Client) GetIssue(ctx context.Context, number int) (forges.Issue, error) {
	issue, err := c.f.Issues().Get(ctx, c.owner, c.repo, number)
	if err != nil {
		return forges.Issue{}, err
	}
	return *issue, nil
}

func (c *Client) EnsureLabel(ctx context.Context, name string) error {
	_, err := c.f.Labels().Get(ctx, c.owner, c.repo, name)
	if err == nil {
		return nil
	}
	if !errors.Is(err, forges.ErrNotFound) {
		return fmt.Errorf("get label %q: %w", name, err)
	}
	if _, err := c.f.Labels().Create(ctx, c.owner, c.repo, forges.CreateLabelOpts{
		Name:        name,
		Color:       labelColor,
		Description: "Managed by agentloop",
	}); err != nil {
		return fmt.Errorf("create label %q: %w", name, err)
	}
	return nil
}

func (c *Client) SetLabels(ctx context.Context, number int, labels []string) error {
	// forge replaces the whole label set when Labels is non-nil. Pass a
	// non-nil (possibly empty) slice so an empty set clears labels rather than
	// being treated as "no change".
	if labels == nil {
		labels = []string{}
	}
	_, err := c.f.Issues().Update(ctx, c.owner, c.repo, number, forges.UpdateIssueOpts{
		Labels: labels,
	})
	return err
}

func (c *Client) CreateComment(ctx context.Context, number int, body string) error {
	_, err := c.f.Issues().CreateComment(ctx, c.owner, c.repo, number, body)
	return err
}
