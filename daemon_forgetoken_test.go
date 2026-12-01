package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/configdb"
	"github.com/guettli/agentloop/internal/ghapp"
	"github.com/guettli/agentloop/internal/runstore"
)

func TestGitHubOwnerRepo(t *testing.T) {
	for in, want := range map[string]string{
		"ssh://git@github.com/guettli/agentloop.git": "guettli/agentloop",
		"https://github.com:443/guettli/agentloop":   "guettli/agentloop",
		"https://github.com/guettli/agentloop.git/":  "guettli/agentloop",
		"https://github.com/guettli/agentloop":       "guettli/agentloop",
		"https://github.com/guettli/agentloop.git":   "guettli/agentloop",
		"https://GitHub.com/guettli/agentloop/":      "guettli/agentloop",
		" https://github.com/guettli/dumpall.git  ":  "guettli/dumpall",
	} {
		o, r, err := githubOwnerRepo(in)
		if err != nil || o+"/"+r != want {
			t.Errorf("githubOwnerRepo(%q) = %q, %q, %v; want %s", in, o, r, err, want)
		}
	}
	for _, bad := range []string{"https://gitlab.com/a/b", "https://github.com/a", "https://github.com/a/b/c", "https://github.com//b", "::",
		"git@github.com:a/b", "http://github.com/a/b", "https://www.github.com/a/b", "github.com/a/b", "ftp://github.com/a/b"} {
		if _, _, err := githubOwnerRepo(bad); err == nil {
			t.Errorf("githubOwnerRepo(%q) succeeded", bad)
		}
	}
	// Errors never echo credentials from the URL.
	if _, _, err := githubOwnerRepo("https://user:hunter2@gitlab.com/a/b"); err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Errorf("error leaks userinfo: %v", err)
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

func TestForgeTokenSourceRefusals(t *testing.T) {
	ctx := context.Background()
	f := &forgeTokenSource{}
	pod := runstore.PodCaller{Pod: "p", Loop: "demo", RepoURL: "https://github.com/o/demo"}
	_, _, err := f.token(ctx, pod)
	if err == nil || errors.Is(err, runstore.ErrForgeTokenRefused) {
		t.Fatalf("before config: %v; want a retryable error", err)
	}
	loopRepo := "https://github.com/o/demo.git"
	f.setLoader(func(_ context.Context, loop string) (*config.Repo, error) {
		if loop != "demo" {
			return nil, configdb.ErrNotFound
		}
		return &config.Repo{Config: &config.Config{RepoURL: loopRepo}}, nil
	})
	for name, c := range map[string]runstore.PodCaller{
		"no binding":   {Pod: "p", Loop: "demo"},
		"loop gone":    {Pod: "p", Loop: "gone", RepoURL: "https://github.com/o/gone"},
		"repo changed": {Pod: "p", Loop: "demo", RepoURL: "https://github.com/o/other"},
		"not github":   {Pod: "p", Loop: "demo", RepoURL: "https://gitlab.com/o/demo"},
	} {
		if _, _, err := f.token(ctx, c); !errors.Is(err, runstore.ErrForgeTokenRefused) {
			t.Errorf("%s: %v; want ErrForgeTokenRefused", name, err)
		}
	}
	loopRepo = "https://gitlab.com/o/demo"
	if _, _, err := f.token(ctx, pod); !errors.Is(err, runstore.ErrForgeTokenRefused) {
		t.Errorf("loop not on GitHub: %v", err)
	}
}

// End to end through the real Minter against a fake GitHub: the Pod's own,
// still-configured repo gets a token for exactly that repo.
func TestForgeTokenSourceMintsForPodRepo(t *testing.T) {
	var mintedFor []any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.EqualFold(r.URL.Path, "/repos/o/demo/installation"): // GitHub ignores case
			_, _ = io.WriteString(w, `{"id": 9}`)
		case r.Method == http.MethodPost && r.URL.Path == "/app/installations/9/access_tokens":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mintedFor, _ = body["repositories"].([]any)
			_, _ = io.WriteString(w, `{"token":"ghs_ok","expires_at":"`+time.Now().Add(time.Hour).Format(time.RFC3339)+
				`","permissions":{"contents":"write"},"repositories":[{"full_name":"o/demo"}]}`)
		default:
			http.Error(w, "unexpected", http.StatusTeapot)
		}
	}))
	t.Cleanup(srv.Close)
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	m, err := ghapp.New("1", pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(k)}), ghapp.WithBaseURL(srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	f := &forgeTokenSource{minter: m}
	f.setLoader(func(context.Context, string) (*config.Repo, error) {
		return &config.Repo{Config: &config.Config{RepoURL: "https://github.com/O/demo.git"}}, nil
	})
	tok, _, err := f.token(context.Background(), runstore.PodCaller{Pod: "p", Loop: "demo", RepoURL: "https://github.com/o/demo"})
	if err != nil {
		t.Fatal(err)
	}
	if tok != "ghs_ok" || len(mintedFor) != 1 || mintedFor[0] != "demo" {
		t.Fatalf("token %q minted for %v", tok, mintedFor)
	}
}

func TestRepoOnGitHub(t *testing.T) {
	for u, want := range map[string]bool{
		"https://github.com/o/r.git": true,
		"https://gitlab.com/o/r":     false,
		"https://codeberg.org/o/r":   false,
	} {
		if got := repoOnGitHub(u); got != want {
			t.Errorf("repoOnGitHub(%q) = %v, want %v", u, got, want)
		}
	}
}
