package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/guettli/agentloop/internal/config"
)

func TestGitHubOwnerRepo(t *testing.T) {
	for in, want := range map[string]string{
		"https://github.com/guettli/agentloop":      "guettli/agentloop",
		"https://github.com/guettli/agentloop.git":  "guettli/agentloop",
		"https://GitHub.com/guettli/agentloop/":     "guettli/agentloop",
		" https://github.com/guettli/dumpall.git  ": "guettli/dumpall",
	} {
		o, r, err := githubOwnerRepo(in)
		if err != nil || o+"/"+r != want {
			t.Errorf("githubOwnerRepo(%q) = %q, %q, %v; want %s", in, o, r, err, want)
		}
	}
	for _, bad := range []string{"https://gitlab.com/a/b", "https://github.com/a", "https://github.com/a/b/c", "https://github.com//b", "::"} {
		if _, _, err := githubOwnerRepo(bad); err == nil {
			t.Errorf("githubOwnerRepo(%q) succeeded", bad)
		}
	}
}

func TestNewForgeTokenSourceFromEnv(t *testing.T) {
	t.Setenv(envGitHubAppID, "")
	t.Setenv(envGitHubAppKeyFile, "")
	if s, err := newForgeTokenSourceFromEnv(); s != nil || err != nil {
		t.Fatalf("unset: %v, %v; want nil, nil", s, err)
	}
	t.Setenv(envGitHubAppID, "1")
	if _, err := newForgeTokenSourceFromEnv(); err == nil || !strings.Contains(err.Error(), "both") {
		t.Fatalf("half configured: %v", err)
	}
}

func TestForgeTokenSourceBeforeConfigAndBadRepo(t *testing.T) {
	f := &forgeTokenSource{}
	if _, _, err := f.token(context.Background(), "demo"); err == nil {
		t.Fatal("token before the config DB is loaded succeeded")
	}
	f.setLoader(func(context.Context, string) (*config.Repo, error) { return nil, errors.New("no such loop") })
	if _, _, err := f.token(context.Background(), "demo"); err == nil || !strings.Contains(err.Error(), "no such loop") {
		t.Fatalf("missing loop: %v", err)
	}
	f.setLoader(func(context.Context, string) (*config.Repo, error) {
		return &config.Repo{Config: &config.Config{RepoURL: "https://gitlab.com/a/b"}}, nil
	})
	if _, _, err := f.token(context.Background(), "demo"); err == nil {
		t.Fatal("non-GitHub repo succeeded")
	}
}
