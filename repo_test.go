package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/guettli/agentloop/internal/webui/apiv1"
)

// TestBuildRepoCreateRequiredFields pins the client-side validation: name,
// repo-url and at least one username are rejected before any network round-trip
// so a typo surfaces immediately rather than as a 400 from the daemon.
func TestBuildRepoCreateRequiredFields(t *testing.T) {
	base := repoAddOptions{repoURL: "https://github.com/o/r", usernames: []string{"guettli"}}

	if _, err := buildRepoCreate("", base); err == nil {
		t.Error("empty name should be rejected")
	}
	noURL := base
	noURL.repoURL = ""
	if _, err := buildRepoCreate("demo", noURL); err == nil {
		t.Error("empty --repo-url should be rejected")
	}
	noUser := base
	noUser.usernames = nil
	if _, err := buildRepoCreate("demo", noUser); err == nil {
		t.Error("missing --username should be rejected")
	}
	if _, err := buildRepoCreate("demo", base); err != nil {
		t.Errorf("valid options should build: %v", err)
	}
}

// TestBuildRepoCreateMapsFlags asserts every optional flag lands on the right
// field of the request body, including the pointer fields (webhook secret,
// acpx-config read from a file, seed-prompts opt-out).
func TestBuildRepoCreateMapsFlags(t *testing.T) {
	acpxPath := filepath.Join(t.TempDir(), "acpx.yaml")
	acpxYAML := "agent: claude\nglobalArgs: [--approve-all]\n"
	if err := os.WriteFile(acpxPath, []byte(acpxYAML), 0o644); err != nil {
		t.Fatalf("write acpx file: %v", err)
	}
	opts := repoAddOptions{
		repoURL:        "https://github.com/o/r",
		usernames:      []string{"alice", "bob"},
		botUsernames:   []string{"github-actions[bot]"},
		mentionBot:     "agentloop-bot",
		exclusionLabel: []string{"NeedSupervisor"},
		workerImage:    "ghcr.io/o/img:latest",
		devcontainer:   true,
		webhookSecret:  "0123456789abcdef0123",
		acpxConfigFile: acpxPath,
		noSeedPrompts:  true,
	}
	body, err := buildRepoCreate("demo", opts)
	if err != nil {
		t.Fatalf("buildRepoCreate: %v", err)
	}
	if body.Name != "demo" || body.Identity.RepoURL != opts.repoURL {
		t.Errorf("name/url not mapped: %+v", body)
	}
	if len(body.Identity.Usernames) != 2 || body.Identity.BotUsername != "agentloop-bot" {
		t.Errorf("identity not mapped: %+v", body.Identity)
	}
	if body.Identity.BotUsernames[0] != "github-actions[bot]" || body.Identity.ExclusionLabels[0] != "NeedSupervisor" {
		t.Errorf("bot/exclusion not mapped: %+v", body.Identity)
	}
	if body.Infra.WorkerImage != opts.workerImage || !body.Infra.Devcontainer {
		t.Errorf("infra not mapped: %+v", body.Infra)
	}
	if body.WebhookSecret == nil || *body.WebhookSecret != opts.webhookSecret {
		t.Errorf("webhook secret not mapped: %+v", body.WebhookSecret)
	}
	if body.AcpxConfig == nil || *body.AcpxConfig != acpxYAML {
		t.Errorf("acpx-config not read from file: %+v", body.AcpxConfig)
	}
	if body.SeedDefaultPrompts == nil || *body.SeedDefaultPrompts {
		t.Errorf("--no-seed-prompts should set seedDefaultPrompts=false: %+v", body.SeedDefaultPrompts)
	}
}

// TestBuildRepoCreateOmitsUnsetPointers keeps the request body minimal: the
// optional pointer fields stay nil when their flags are unset, so the server
// applies its own defaults (built-in acpx-config, seeded prompts) instead of
// the client sending zero values that would override them.
func TestBuildRepoCreateOmitsUnsetPointers(t *testing.T) {
	body, err := buildRepoCreate("demo", repoAddOptions{
		repoURL:   "https://github.com/o/r",
		usernames: []string{"guettli"},
	})
	if err != nil {
		t.Fatalf("buildRepoCreate: %v", err)
	}
	if body.WebhookSecret != nil || body.AcpxConfig != nil || body.SeedDefaultPrompts != nil {
		t.Errorf("unset optional flags should leave pointers nil: %+v", body)
	}
}

// TestPostRepoCreateSuccess drives the happy path against an httptest server:
// the bearer header and JSON body are sent, and the 201 view is decoded.
func TestPostRepoCreateSuccess(t *testing.T) {
	var gotAuth, gotPath string
	var gotBody apiv1.RepoCreate
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(apiv1.RepoConfigView{
			Name:     gotBody.Name,
			Identity: apiv1.RepoIdentity{RepoURL: gotBody.Identity.RepoURL},
		})
	}))
	defer srv.Close()

	body := apiv1.RepoCreate{
		Name:     "demo",
		Identity: apiv1.RepoIdentity{RepoURL: "https://github.com/o/r", Usernames: []string{"guettli"}},
	}
	view, err := postRepoCreate(context.Background(), srv.Client(), srv.URL+"/", "agl_secret", body)
	if err != nil {
		t.Fatalf("postRepoCreate: %v", err)
	}
	if gotAuth != "Bearer agl_secret" {
		t.Errorf("auth header = %q, want Bearer agl_secret", gotAuth)
	}
	if gotPath != "/api/v1/repos" {
		t.Errorf("path = %q, want /api/v1/repos (trailing slash on server should be trimmed)", gotPath)
	}
	if gotBody.Name != "demo" || view.Name != "demo" {
		t.Errorf("round-trip name mismatch: sent %q, got view %q", gotBody.Name, view.Name)
	}
}

// TestPostRepoCreateErrorMapping covers the non-201 statuses the daemon returns
// (409 duplicate, 502 onboarding, 503 no config-db). Each must surface the
// server's own {"error"} message so an automated caller logs the real reason.
func TestPostRepoCreateErrorMapping(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"conflict", http.StatusConflict, `{"error":"repo \"demo\" already exists"}`, "already exists"},
		{"onboarding", http.StatusBadGateway, `{"error":"onboarding failed: install webhook"}`, "onboarding failed"},
		{"no-config-db", http.StatusServiceUnavailable, `{"error":"repo config store is not configured","code":"config-db-not-configured"}`, "not configured"},
		{"non-json", http.StatusInternalServerError, "boom", "boom"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()

			_, err := postRepoCreate(context.Background(), srv.Client(), srv.URL, "t",
				apiv1.RepoCreate{Name: "demo"})
			if err == nil {
				t.Fatalf("status %d should produce an error", tc.status)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q should contain %q", err.Error(), tc.want)
			}
		})
	}
}

// TestRunRepoAddRequiresServerAndToken pins the two connection preconditions so
// a caller who forgot to set $AGENTLOOP_SERVER / $AGENTLOOP_TOKEN gets a clear
// message naming the env var rather than a confusing dial error.
func TestRunRepoAddRequiresServerAndToken(t *testing.T) {
	err := runRepoAdd(context.Background(), &bytes.Buffer{}, "demo", repoAddOptions{token: "t"})
	if err == nil || !strings.Contains(err.Error(), "--server") {
		t.Errorf("missing server should be reported, got: %v", err)
	}
	err = runRepoAdd(context.Background(), &bytes.Buffer{}, "demo", repoAddOptions{server: "https://x"})
	if err == nil || !strings.Contains(err.Error(), "--token") {
		t.Errorf("missing token should be reported, got: %v", err)
	}
}
