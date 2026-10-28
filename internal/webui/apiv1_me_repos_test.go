package webui

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	forges "github.com/git-pkgs/forge"

	"github.com/guettli/agentloop/internal/webui/apiv1"
)

func TestListMyForgeReposHappyPath(t *testing.T) {
	s, _, _ := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")

	var gotDomain, gotToken, gotLogin string
	s.cfg.ListForgeRepos = func(_ context.Context, domain, token, login, _ string) ([]forges.Repository, error) {
		gotDomain, gotToken, gotLogin = domain, token, login
		return []forges.Repository{
			{
				FullName:    "alice/widget",
				Owner:       "alice",
				Name:        "widget",
				Description: "A widget.",
				HTMLURL:     "https://example.com/alice/widget",
				CloneURL:    "https://example.com/alice/widget.git",
				Private:     true,
				UpdatedAt:   time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC),
			},
			{
				FullName: "alice/fork-of-thing",
				Owner:    "alice",
				Name:     "fork-of-thing",
				HTMLURL:  "https://example.com/alice/fork-of-thing",
				Fork:     true,
				Archived: true,
			},
		}, nil
	}

	w := authedAPI(t, s, http.MethodGet, "/api/v1/me/forge-repos", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	// The lister was driven with the connected identity's domain, decrypted PAT
	// and resolved login.
	if gotDomain != "example.com" || gotToken != "agl_user_pat" || gotLogin != "alice" {
		t.Errorf("lister got domain=%q token=%q login=%q", gotDomain, gotToken, gotLogin)
	}

	var got apiv1.ForgeReposView
	decode(t, w, &got)
	if got.ForgeBase != "example.com" {
		t.Errorf("forgeBase = %q, want example.com", got.ForgeBase)
	}
	if len(got.Repos) != 2 {
		t.Fatalf("repos = %d, want 2 — %+v", len(got.Repos), got.Repos)
	}
	first := got.Repos[0]
	if first.FullName != "alice/widget" || first.RepoURL != "https://example.com/alice/widget" {
		t.Errorf("first repo = %+v", first)
	}
	if first.HtmlURL != "https://example.com/alice/widget" {
		t.Errorf("htmlURL = %q", first.HtmlURL)
	}
	if !first.Private || first.Fork || first.Archived {
		t.Errorf("first flags private=%v fork=%v archived=%v", first.Private, first.Fork, first.Archived)
	}
	if first.Description == nil || *first.Description != "A widget." {
		t.Errorf("description = %v", first.Description)
	}
	if first.UpdatedAt == nil || !first.UpdatedAt.Equal(time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("updatedAt = %v", first.UpdatedAt)
	}
	second := got.Repos[1]
	if !second.Fork || !second.Archived {
		t.Errorf("second flags fork=%v archived=%v", second.Fork, second.Archived)
	}
	if second.Description != nil {
		t.Errorf("second description = %v, want nil (empty omitted)", second.Description)
	}
	if second.UpdatedAt != nil {
		t.Errorf("second updatedAt = %v, want nil (zero omitted)", second.UpdatedAt)
	}
}

func TestListMyForgeReposNoIdentity(t *testing.T) {
	s, _, _ := newActionTestServer(t)
	// No connectForge: the caller has no forge identity.
	called := false
	s.cfg.ListForgeRepos = func(context.Context, string, string, string, string) ([]forges.Repository, error) {
		called = true
		return nil, nil
	}
	w := authedAPI(t, s, http.MethodGet, "/api/v1/me/forge-repos", "")
	if w.Code != http.StatusConflict {
		t.Fatalf("status %d, want 409 — body=%s", w.Code, w.Body.String())
	}
	var got apiv1.Error
	decode(t, w, &got)
	if got.Code == nil || *got.Code != codeForgeNotConnected {
		t.Errorf("code = %v, want %q", got.Code, codeForgeNotConnected)
	}
	if called {
		t.Error("lister was called despite no connected identity")
	}
}

func TestListMyForgeReposForgeError(t *testing.T) {
	s, _, _ := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")
	s.cfg.ListForgeRepos = func(context.Context, string, string, string, string) ([]forges.Repository, error) {
		return nil, errors.New("the forge rejected the token")
	}
	w := authedAPI(t, s, http.MethodGet, "/api/v1/me/forge-repos", "")
	if w.Code != http.StatusBadGateway {
		t.Fatalf("status %d, want 502 — body=%s", w.Code, w.Body.String())
	}
	if body := w.Body.String(); !strings.Contains(body, "the forge rejected the token") {
		t.Errorf("body does not surface the forge error verbatim: %s", body)
	}
}
