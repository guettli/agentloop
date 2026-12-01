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
	"github.com/guettli/agentloop/internal/configdb"
	"github.com/guettli/agentloop/internal/ghapp"
	"github.com/guettli/agentloop/internal/runstore"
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

// token implements runstore.ForgeTokenFunc. It mints for the repo the Pod
// was dispatched for, and only while that is still the loop's configured
// repo: a loop edited or re-created under the same name must not hand a
// running Pod a token for a different repo.
func (f *forgeTokenSource) token(ctx context.Context, caller runstore.PodCaller) (string, time.Time, error) {
	f.mu.RLock()
	load := f.load
	f.mu.RUnlock()
	if load == nil {
		return "", time.Time{}, errors.New("config not loaded yet") // retryable
	}
	if caller.RepoURL == "" {
		return "", time.Time{}, fmt.Errorf("%w: Pod %s has no repo binding (dispatched by an older leader)", runstore.ErrForgeTokenRefused, caller.Pod)
	}
	podOwner, podRepo, err := githubOwnerRepo(caller.RepoURL)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("%w: Pod %s: %w", runstore.ErrForgeTokenRefused, caller.Pod, err)
	}
	repo, err := load(ctx, caller.Loop)
	if errors.Is(err, configdb.ErrNotFound) {
		return "", time.Time{}, fmt.Errorf("%w: loop %q no longer exists", runstore.ErrForgeTokenRefused, caller.Loop)
	}
	if err != nil {
		return "", time.Time{}, fmt.Errorf("load loop %q: %w", caller.Loop, err)
	}
	owner, name, err := githubOwnerRepo(repo.Config.RepoURL)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("%w: loop %q: %w", runstore.ErrForgeTokenRefused, caller.Loop, err)
	}
	if !strings.EqualFold(owner+"/"+name, podOwner+"/"+podRepo) {
		return "", time.Time{}, fmt.Errorf("%w: Pod %s was dispatched for %s/%s, loop %q is now %s/%s",
			runstore.ErrForgeTokenRefused, caller.Pod, podOwner, podRepo, caller.Loop, owner, name)
	}
	t, err := f.minter.Token(ctx, owner, name)
	if errors.Is(err, ghapp.ErrNotInstalled) || errors.Is(err, ghapp.ErrWiderGrant) {
		return "", time.Time{}, fmt.Errorf("%w: %w", runstore.ErrForgeTokenRefused, err)
	}
	if err != nil {
		return "", time.Time{}, err
	}
	return t.Value, t.Expires, nil
}

// githubOwnerRepo splits a github.com repository URL (https or ssh) into owner
// and name. Other hosts are refused: the App only exists on github.com.
// Errors never echo the URL, which may carry credentials.
func githubOwnerRepo(repoURL string) (string, string, error) {
	u, err := url.Parse(strings.TrimSpace(repoURL))
	if err != nil {
		return "", "", errors.New("repo URL does not parse")
	}
	if u.Scheme != "https" && u.Scheme != "ssh" {
		return "", "", fmt.Errorf("repo URL scheme %q is not https or ssh", u.Scheme)
	}
	if !strings.EqualFold(u.Hostname(), "github.com") {
		return "", "", fmt.Errorf("repo host %q is not github.com", u.Hostname())
	}
	parts := strings.Split(strings.TrimSuffix(strings.Trim(u.Path, "/"), ".git"), "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", fmt.Errorf("repo path %q is not /<owner>/<repo>", u.Path)
	}
	return parts[0], parts[1], nil
}
