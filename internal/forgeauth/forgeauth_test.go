package forgeauth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/webui/store"
)

func TestVerifyGitHubHappyPath(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/user" {
			t.Errorf("path = %q, want /user", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer ghp_abc" {
			t.Errorf("auth header = %q", got)
		}
		w.Header().Set("X-OAuth-Scopes", "repo, read:org")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"login":"octocat"}`))
	}))
	defer srv.Close()

	v := &Verifier{BaseURLOverride: srv.URL}
	id, err := v.Verify(context.Background(), store.ForgeProviderGitHub, "github.com", "ghp_abc")
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if id.Login != "octocat" {
		t.Fatalf("login = %q, want octocat", id.Login)
	}
	if len(id.Scopes) != 2 || id.Scopes[0] != "repo" || id.Scopes[1] != "read:org" {
		t.Fatalf("scopes = %v", id.Scopes)
	}
}

// TestVerifyGitHubTokenExpiry: the PAT expiry GitHub reports on /user is
// captured so the banner can warn before the personal token dies.
func TestVerifyGitHubTokenExpiry(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("github-authentication-token-expiration", "2026-10-31 20:13:34 UTC")
		_, _ = w.Write([]byte(`{"login":"octocat"}`))
	}))
	defer srv.Close()

	v := &Verifier{BaseURLOverride: srv.URL}
	id, err := v.Verify(context.Background(), store.ForgeProviderGitHub, "github.com", "ghp_abc")
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	want := time.Date(2026, 10, 31, 20, 13, 34, 0, time.UTC)
	if !id.ExpiresAt.Equal(want) {
		t.Fatalf("ExpiresAt = %v, want %v", id.ExpiresAt, want)
	}
}

func TestVerifyGiteaHappyPath(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"login":"alice"}`))
	}))
	defer srv.Close()

	v := &Verifier{BaseURLOverride: srv.URL}
	id, err := v.Verify(context.Background(), store.ForgeProviderGitea, "codeberg.org", "tok")
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if id.Login != "alice" {
		t.Fatalf("login = %q, want alice", id.Login)
	}
}

func TestVerifyGitLabUsesUsernameField(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"username":"bob","login":"ignored"}`))
	}))
	defer srv.Close()

	v := &Verifier{BaseURLOverride: srv.URL}
	id, err := v.Verify(context.Background(), store.ForgeProviderGitLab, "gitlab.com", "tok")
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if id.Login != "bob" {
		t.Fatalf("login = %q, want bob", id.Login)
	}
}

func TestVerifyInvalidToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	v := &Verifier{BaseURLOverride: srv.URL}
	_, err := v.Verify(context.Background(), store.ForgeProviderGitHub, "github.com", "bad")
	if !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("err = %v, want ErrInvalidToken", err)
	}
}

func TestVerifyServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("boom"))
	}))
	defer srv.Close()

	v := &Verifier{BaseURLOverride: srv.URL}
	_, err := v.Verify(context.Background(), store.ForgeProviderGitHub, "github.com", "tok")
	if err == nil || errors.Is(err, ErrInvalidToken) {
		t.Fatalf("err = %v, want a non-ErrInvalidToken error", err)
	}
}

func TestVerifyUnknownProvider(t *testing.T) {
	v := &Verifier{}
	if _, err := v.Verify(context.Background(), "bitbucket", "x", "y"); err == nil {
		t.Fatal("unknown provider should error")
	}
}

func TestVerifyEmptyInputs(t *testing.T) {
	v := &Verifier{}
	if _, err := v.Verify(context.Background(), store.ForgeProviderGitHub, "", "tok"); err == nil {
		t.Fatal("empty domain should error")
	}
	if _, err := v.Verify(context.Background(), store.ForgeProviderGitHub, "github.com", ""); err == nil {
		t.Fatal("empty token should error")
	}
}

func TestVerifyEmptyLogin(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	v := &Verifier{BaseURLOverride: srv.URL}
	if _, err := v.Verify(context.Background(), store.ForgeProviderGitHub, "github.com", "tok"); err == nil {
		t.Fatal("empty login should error")
	}
}
