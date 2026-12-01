package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/ghapp"
)

// forgeTokenSource serves runstore.GetForgeToken: it maps a worker's loop to
// that loop's GitHub repository and mints a GitHub App token for exactly that
// repository (issue #1623).
type forgeTokenSource struct {
	minter *ghapp.Minter

	mu sync.RWMutex
	// load returns a loop's config. It is set once the config DB is open,
	// which happens after the RunStore server starts.
	load func(ctx context.Context, loop string) (*config.Repo, error)
}

// newForgeTokenSourceFromEnv returns nil when no GitHub App is configured
// (workers then keep their own forge token), and an error when only half of
// the configuration is set.
func newForgeTokenSourceFromEnv() (*forgeTokenSource, error) {
	appID := strings.TrimSpace(os.Getenv(envGitHubAppID))
	keyFile := strings.TrimSpace(os.Getenv(envGitHubAppKeyFile))
	if appID == "" && keyFile == "" {
		return nil, nil
	}
	if appID == "" || keyFile == "" {
		return nil, fmt.Errorf("set both %s and %s, or neither", envGitHubAppID, envGitHubAppKeyFile)
	}
	m, err := ghapp.NewFromFile(appID, keyFile)
	if err != nil {
		return nil, err
	}
	return &forgeTokenSource{minter: m}, nil
}

func (f *forgeTokenSource) setLoader(load func(ctx context.Context, loop string) (*config.Repo, error)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.load = load
}

// token implements runstore.ForgeTokenFunc.
func (f *forgeTokenSource) token(ctx context.Context, loop string) (string, time.Time, error) {
	f.mu.RLock()
	load := f.load
	f.mu.RUnlock()
	if load == nil {
		return "", time.Time{}, errors.New("config not loaded yet")
	}
	repo, err := load(ctx, loop)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("load loop config: %w", err)
	}
	owner, name, err := githubOwnerRepo(repo.Config.RepoURL)
	if err != nil {
		return "", time.Time{}, err
	}
	t, err := f.minter.Token(ctx, owner, name)
	if err != nil {
		return "", time.Time{}, err
	}
	return t.Value, t.Expires, nil
}

// githubOwnerRepo splits a github.com repository URL into owner and name.
// Other hosts are refused: the App only exists on github.com.
func githubOwnerRepo(repoURL string) (string, string, error) {
	u, err := url.Parse(strings.TrimSpace(repoURL))
	if err != nil {
		return "", "", fmt.Errorf("repo URL %q: %w", repoURL, err)
	}
	if !strings.EqualFold(u.Host, "github.com") {
		return "", "", fmt.Errorf("repo URL %q is not on github.com", repoURL)
	}
	parts := strings.Split(strings.TrimSuffix(strings.Trim(u.Path, "/"), ".git"), "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", fmt.Errorf("repo URL %q is not https://github.com/<owner>/<repo>", repoURL)
	}
	return parts[0], parts[1], nil
}
