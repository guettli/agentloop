package webui

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/configdb"
	"github.com/guettli/agentloop/internal/webui/apiv1"
	storepkg "github.com/guettli/agentloop/internal/webui/store"
)

// newTestServerWithConfigDB seeds a *configdb.Store with the "demo" repo the
// existing tests already know about, then wires it into a Web UI server so
// the /api/v1/repos endpoints have something to read and edit.
func newTestServerWithConfigDB(t *testing.T) (*Server, *configdb.Store) {
	t.Helper()
	s, _ := newTestServer(t)
	dbPath := filepath.Join(t.TempDir(), "config.db")
	store, err := configdb.Open(dbPath)
	if err != nil {
		t.Fatalf("configdb.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	seedDemoRepo(t, store)
	s.cfg.ConfigDB = store
	return s, store
}

// seedDemoRepo writes a fully-populated repo named "demo" via UpsertRepo so
// every PATCH test has a starting state whose fields exercise the code paths
// (non-empty allowlists, an idle/stuck window in the section-specific update).
func seedDemoRepo(t *testing.T, store *configdb.Store) {
	t.Helper()
	repo := &config.Repo{
		Name: "demo",
		Dir:  "/tmp/demo",
		Config: &config.Config{
			RepoURL:              "https://example.com/x/y",
			Usernames:            []string{"alice"},
			BotUsernames:         []string{"gitea-actions"},
			BotUsername:          "agentloop-bot",
			ExclusionLabels:      []string{"NeedSupervisor"},
			HeadBranch:           config.DefaultHeadBranch,
			RateLimitWindow:      config.DefaultRateLimitWindow,
			RateLimitMax:         config.DefaultRateLimitMax,
			DefaultPrompts:       true,
			IdleAlertWindow:      config.DefaultIdleAlertWindow,
			StuckAlertWindow:     config.DefaultStuckAlertWindow,
			SupervisorNotifyURLs: []string{"generic://example.com/hook"},
			WorkerImage:          "ghcr.io/example/worker:v0",
			Devcontainer:         false,
			WebhookSecret:        "0123456789abcdef0",
		},
		Prompts: []*config.Prompt{demoPlanPrompt()},
		Builtin: map[string]bool{},
	}
	if err := store.UpsertRepo(context.Background(), repo); err != nil {
		t.Fatalf("seed UpsertRepo: %v", err)
	}
}

// demoPlanPrompt is a minimal valid plan prompt so Repo.Validate has one entry
// in Prompts. The actual field values are unimportant to the repo-edit tests.
func demoPlanPrompt() *config.Prompt {
	p := &config.Prompt{
		Name:                        "plan",
		Path:                        "/tmp/demo/prompts/plan.md",
		InputLabel:                  "loop/plan",
		InProcessLabel:              "loop/plan-in-process",
		OutputLabel:                 "loop/plan-done",
		Concurrency:                 config.DefaultConcurrency,
		Timeout:                     config.DefaultTimeout,
		MaxRestarts:                 config.DefaultMaxRestarts,
		MaxInfraRetries:             config.DefaultMaxInfraRetries,
		MaxTimeouts:                 config.DefaultMaxTimeouts,
		MaxCIFixes:                  config.DefaultMaxCIFixes,
		CIPendingTimeout:            config.DefaultCIPendingTimeout,
		MaxIssueUpdates:             config.DefaultMaxIssueUpdates,
		MaxPRFeedback:               config.DefaultMaxPRFeedback,
		AutoMergeLabel:              config.DefaultAutoMergeLabel,
		WaitingForReviewLabel:       config.DefaultWaitingForReviewLabel,
		MergeMethod:                 config.DefaultMergeMethod,
		MaxConflictFixes:            config.DefaultMaxConflictFixes,
		MergeFixConcurrency:         config.DefaultMergeFixConcurrency,
		MaxUnknownMergeabilityPolls: config.DefaultMaxUnknownMergeabilityPolls,
		Body:                        "# Plan",
	}
	return p
}

// TestAPIv1ListRepos exercises the read side end-to-end: the seeded demo repo
// round-trips through GET /api/v1/repos with the same shape a PATCH sees back.
func TestAPIv1ListRepos(t *testing.T) {
	s, _ := newTestServerWithConfigDB(t)
	w := authedAPI(t, s, http.MethodGet, "/api/v1/repos", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	var got []apiv1.RepoConfigView
	decode(t, w, &got)
	if len(got) != 1 {
		t.Fatalf("len(repos) = %d, want 1", len(got))
	}
	if got[0].Name != "demo" {
		t.Errorf("Name = %q, want %q", got[0].Name, "demo")
	}
	if got[0].Identity.RepoURL != "https://example.com/x/y" {
		t.Errorf("Identity.RepoURL = %q", got[0].Identity.RepoURL)
	}
	if len(got[0].Identity.Usernames) != 1 || got[0].Identity.Usernames[0] != "alice" {
		t.Errorf("Identity.Usernames = %v", got[0].Identity.Usernames)
	}
	if got[0].Infra.WorkerImage != "ghcr.io/example/worker:v0" {
		t.Errorf("Infra.WorkerImage = %q", got[0].Infra.WorkerImage)
	}
	if !got[0].Webhook.WebhookSecretSet {
		t.Errorf("Webhook.WebhookSecretSet = false, want true (seed has a secret configured)")
	}
	// The default test server does not wire Data.WebhookStatus (there is no
	// live mirror to observe), so WebhookActive must default to true and carry
	// no reason — mirroring LoopView.WebhookConfigured (issue #713) so the SPA
	// does not warn on a signal it cannot see.
	if !got[0].Webhook.WebhookActive {
		t.Errorf("Webhook.WebhookActive = false, want true by default when Data.WebhookStatus is unwired")
	}
	if got[0].Webhook.WebhookReason != nil {
		t.Errorf("Webhook.WebhookReason = %q, want nil when active", *got[0].Webhook.WebhookReason)
	}
}

// TestAPIv1ListReposWebhookStatus proves the live webhookActive/webhookReason
// pair flows through from Data.WebhookStatus into the repo edit view, the same
// daemon-only signal LoopView surfaces (issue #713). It is the repo-side
// parallel of TestAPIv1ListLoopsWebhookStatus.
func TestAPIv1ListReposWebhookStatus(t *testing.T) {
	s, _ := newTestServerWithConfigDB(t)
	// Simulate the daemon's mirrorRegistry.webhookStatusFor reporting a
	// not-wired webhook for this repo.
	s.cfg.Data.WebhookStatus = func(loop string) (bool, string) {
		if loop == "demo" {
			return false, "auto-install failed: 403 admin:repo_hook missing"
		}
		return true, ""
	}
	w := authedAPI(t, s, http.MethodGet, "/api/v1/repos", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	var got []apiv1.RepoConfigView
	decode(t, w, &got)
	if len(got) != 1 {
		t.Fatalf("len(repos) = %d, want 1", len(got))
	}
	if got[0].Webhook.WebhookActive {
		t.Errorf("Webhook.WebhookActive = true, want false; got=%+v", got[0].Webhook)
	}
	if got[0].Webhook.WebhookReason == nil || !strings.Contains(*got[0].Webhook.WebhookReason, "auto-install failed") {
		t.Errorf("Webhook.WebhookReason = %v, want the daemon's reason", got[0].Webhook.WebhookReason)
	}
}

// TestAPIv1GetRepoWebhookSecretWriteOnly is the acceptance guard for issue
// #696: the read side must never leak the plaintext webhook secret. Both the
// list and single-repo endpoints only surface a presence flag; a substring
// search over the raw body catches any future regression that puts the value
// back on the wire.
func TestAPIv1GetRepoWebhookSecretWriteOnly(t *testing.T) {
	s, _ := newTestServerWithConfigDB(t)
	const secret = "0123456789abcdef0"
	for _, target := range []string{"/api/v1/repos", "/api/v1/repos/demo"} {
		t.Run(target, func(t *testing.T) {
			w := authedAPI(t, s, http.MethodGet, target, "")
			if w.Code != http.StatusOK {
				t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
			}
			if strings.Contains(w.Body.String(), secret) {
				t.Errorf("GET %s leaked the plaintext webhook secret in the body: %s", target, w.Body.String())
			}
		})
	}
}

// TestAPIv1GetRepoNotFound covers the ErrNotFound → 404 translation. The
// endpoint must NOT leak configdb error text, so we only check the status
// code and the machine-readable code field.
func TestAPIv1GetRepoNotFound(t *testing.T) {
	s, _ := newTestServerWithConfigDB(t)
	w := authedAPI(t, s, http.MethodGet, "/api/v1/repos/missing", "")
	if w.Code != http.StatusNotFound {
		t.Fatalf("status %d, want 404, body=%s", w.Code, w.Body.String())
	}
}

// TestAPIv1ReposConfigDBUnavailable pins the daemon-not-configured branch: the
// endpoint returns 503 with the `config-db-not-configured` code so the SPA can
// hide the edit forms instead of surfacing broken buttons.
func TestAPIv1ReposConfigDBUnavailable(t *testing.T) {
	s, _ := newTestServer(t)
	for _, e := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/repos"},
		{http.MethodPost, "/api/v1/repos"},
		{http.MethodGet, "/api/v1/repos/demo"},
		{http.MethodDelete, "/api/v1/repos/demo"},
		{http.MethodPatch, "/api/v1/repos/demo/identity"},
		{http.MethodPatch, "/api/v1/repos/demo/alerts"},
		{http.MethodPatch, "/api/v1/repos/demo/infra"},
		{http.MethodGet, "/api/v1/repos/demo/acpx-config"},
		{http.MethodPatch, "/api/v1/repos/demo/acpx-config"},
		{http.MethodPatch, "/api/v1/repos/demo/webhook"},
	} {
		t.Run(e.method+" "+e.path, func(t *testing.T) {
			body := "{}"
			if e.method == http.MethodGet {
				body = ""
			}
			w := authedAPI(t, s, e.method, e.path, body)
			if w.Code != http.StatusServiceUnavailable {
				t.Fatalf("status %d, want 503, body=%s", w.Code, w.Body.String())
			}
			var e apiv1.Error
			decode(t, w, &e)
			if e.Code == nil || *e.Code != errCodeConfigDBNotConfigured {
				t.Errorf("Error.Code = %v, want %q", e.Code, errCodeConfigDBNotConfigured)
			}
		})
	}
}

// TestAPIv1UpdateRepoIdentity is the acceptance test called out in the issue:
// PATCH a field via the API, then confirm the change is visible through the
// same *configdb.Store the tick engine reads — no reload dance.
func TestAPIv1UpdateRepoIdentity(t *testing.T) {
	s, store := newTestServerWithConfigDB(t)
	body := `{
		"repoURL": "https://example.com/x/y",
		"usernames": ["alice", "bob"],
		"botUsernames": ["gitea-actions", "renovate[bot]"],
		"botUsername": "answer-bot",
		"exclusionLabels": ["skip", "duplicate"]
	}`
	w := authedAPI(t, s, http.MethodPatch, "/api/v1/repos/demo/identity", body)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	var got apiv1.RepoConfigView
	decode(t, w, &got)
	if len(got.Identity.Usernames) != 2 || got.Identity.Usernames[1] != "bob" {
		t.Errorf("response Identity.Usernames = %v", got.Identity.Usernames)
	}
	// Reload via configdb.Store to confirm the tick engine would observe the
	// same values (the whole point of #684: no reload dance).
	repo, err := store.LoadOne(context.Background(), "demo")
	if err != nil {
		t.Fatalf("LoadOne: %v", err)
	}
	if repo.Config.BotUsername != "answer-bot" {
		t.Errorf("Config.BotUsername = %q, want %q", repo.Config.BotUsername, "answer-bot")
	}
	if len(repo.Config.Usernames) != 2 || repo.Config.Usernames[1] != "bob" {
		t.Errorf("Config.Usernames = %v", repo.Config.Usernames)
	}
	if len(repo.Config.BotUsernames) != 2 || repo.Config.BotUsernames[1] != "renovate[bot]" {
		t.Errorf("Config.BotUsernames = %v", repo.Config.BotUsernames)
	}
	if len(repo.Config.ExclusionLabels) != 2 {
		t.Errorf("Config.ExclusionLabels = %v", repo.Config.ExclusionLabels)
	}
}

// TestAPIv1UpdateRepoIdentityRejectsInvalid pins that Config.Validate's
// "usernames non-empty" rule surfaces as a 400 rather than a 500 or a
// mid-migration partial write.
func TestAPIv1UpdateRepoIdentityRejectsInvalid(t *testing.T) {
	s, store := newTestServerWithConfigDB(t)
	body := `{
		"repoURL": "https://example.com/x/y",
		"usernames": [],
		"botUsernames": [],
		"botUsername": "",
		"exclusionLabels": []
	}`
	w := authedAPI(t, s, http.MethodPatch, "/api/v1/repos/demo/identity", body)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400 — body=%s", w.Code, w.Body.String())
	}
	// The failed write must not corrupt the DB: the store still holds the
	// seeded username after the rejected PATCH.
	repo, err := store.LoadOne(context.Background(), "demo")
	if err != nil {
		t.Fatalf("LoadOne: %v", err)
	}
	if len(repo.Config.Usernames) != 1 || repo.Config.Usernames[0] != "alice" {
		t.Errorf("rejected write leaked into DB; usernames = %v", repo.Config.Usernames)
	}
}

// TestAPIv1UpdateRepoAlerts covers the duration round-trip: seconds on the
// wire, time.Duration in the store, seconds again in the response.
func TestAPIv1UpdateRepoAlerts(t *testing.T) {
	s, store := newTestServerWithConfigDB(t)
	body := `{
		"idleAlertWindowSeconds": 900,
		"stuckAlertWindowSeconds": 120,
		"supervisorNotifyURLs": ["generic://example.com/one", "generic://example.com/two"]
	}`
	w := authedAPI(t, s, http.MethodPatch, "/api/v1/repos/demo/alerts", body)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	var got apiv1.RepoConfigView
	decode(t, w, &got)
	if got.Alerts.IdleAlertWindowSeconds != 900 {
		t.Errorf("IdleAlertWindowSeconds = %d, want 900", got.Alerts.IdleAlertWindowSeconds)
	}
	if got.Alerts.StuckAlertWindowSeconds != 120 {
		t.Errorf("StuckAlertWindowSeconds = %d, want 120", got.Alerts.StuckAlertWindowSeconds)
	}
	if len(got.Alerts.SupervisorNotifyURLs) != 2 {
		t.Errorf("SupervisorNotifyURLs = %v", got.Alerts.SupervisorNotifyURLs)
	}
	repo, err := store.LoadOne(context.Background(), "demo")
	if err != nil {
		t.Fatalf("LoadOne: %v", err)
	}
	if repo.Config.IdleAlertWindow != 15*time.Minute {
		t.Errorf("Config.IdleAlertWindow = %s, want 15m", repo.Config.IdleAlertWindow)
	}
	if repo.Config.StuckAlertWindow != 2*time.Minute {
		t.Errorf("Config.StuckAlertWindow = %s, want 2m", repo.Config.StuckAlertWindow)
	}
}

// TestAPIv1UpdateRepoInfra flips both fields at once so the round-trip proves
// devcontainer stays a real bool through JSON encoding rather than becoming a
// string / int accidentally.
func TestAPIv1UpdateRepoInfra(t *testing.T) {
	s, store := newTestServerWithConfigDB(t)
	body := `{
		"workerImage": "ghcr.io/example/worker:v99",
		"devcontainer": true
	}`
	w := authedAPI(t, s, http.MethodPatch, "/api/v1/repos/demo/infra", body)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	var got apiv1.RepoConfigView
	decode(t, w, &got)
	if got.Infra.WorkerImage != "ghcr.io/example/worker:v99" || !got.Infra.Devcontainer {
		t.Errorf("Infra = %+v", got.Infra)
	}
	repo, err := store.LoadOne(context.Background(), "demo")
	if err != nil {
		t.Fatalf("LoadOne: %v", err)
	}
	if repo.Config.WorkerImage != "ghcr.io/example/worker:v99" || !repo.Config.Devcontainer {
		t.Errorf("Config after patch: WorkerImage=%q Devcontainer=%v",
			repo.Config.WorkerImage, repo.Config.Devcontainer)
	}
}

// TestAPIv1UpdateRepoWebhook exercises both the happy path and the
// 16-character minimum enforced by Config.validate.
func TestAPIv1UpdateRepoWebhook(t *testing.T) {
	s, store := newTestServerWithConfigDB(t)
	const newSecret = "fedcba9876543210f"
	body := `{"webhookSecret": "` + newSecret + `"}`
	w := authedAPI(t, s, http.MethodPatch, "/api/v1/repos/demo/webhook", body)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	// The PATCH response goes through the same read view, so the plaintext
	// must not appear anywhere in the body — only the presence flag.
	if strings.Contains(w.Body.String(), newSecret) {
		t.Errorf("PATCH response leaked the plaintext webhook secret: %s", w.Body.String())
	}
	var got apiv1.RepoConfigView
	decode(t, w, &got)
	if !got.Webhook.WebhookSecretSet {
		t.Errorf("WebhookSecretSet = false, want true after PATCH with a non-empty secret")
	}
	repo, err := store.LoadOne(context.Background(), "demo")
	if err != nil {
		t.Fatalf("LoadOne: %v", err)
	}
	if repo.Config.WebhookSecret != newSecret {
		t.Errorf("Config.WebhookSecret = %q, want %q", repo.Config.WebhookSecret, newSecret)
	}

	// Setting an empty secret is legal — it disables receipt, and the read
	// side now reports webhookSecretSet=false.
	w = authedAPI(t, s, http.MethodPatch, "/api/v1/repos/demo/webhook", `{"webhookSecret": ""}`)
	if w.Code != http.StatusOK {
		t.Fatalf("empty secret: status %d, body=%s", w.Code, w.Body.String())
	}
	decode(t, w, &got)
	if got.Webhook.WebhookSecretSet {
		t.Errorf("WebhookSecretSet = true after clearing the secret, want false")
	}

	// A non-empty secret shorter than 16 chars must be rejected as 400.
	w = authedAPI(t, s, http.MethodPatch, "/api/v1/repos/demo/webhook", `{"webhookSecret": "tooshort"}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("short secret: status %d, want 400 — body=%s", w.Code, w.Body.String())
	}
}

// TestAPIv1UpdateRepoIdentityMalformedJSON asserts that a bad body surfaces as
// 400 rather than crashing the handler.
func TestAPIv1UpdateRepoIdentityMalformedJSON(t *testing.T) {
	s, _ := newTestServerWithConfigDB(t)
	w := authedAPI(t, s, http.MethodPatch, "/api/v1/repos/demo/identity", "not json")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400 — body=%s", w.Code, w.Body.String())
	}
}

// TestAPIv1UpdateRepoNotFound pins that a PATCH against a non-existent repo
// returns 404 (via configdb.ErrNotFound) rather than a spurious 500.
func TestAPIv1UpdateRepoNotFound(t *testing.T) {
	s, _ := newTestServerWithConfigDB(t)
	body := `{
		"repoURL": "https://example.com/x/y",
		"usernames": ["alice"],
		"botUsernames": [],
		"botUsername": "",
		"exclusionLabels": []
	}`
	w := authedAPI(t, s, http.MethodPatch, "/api/v1/repos/nope/identity", body)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status %d, want 404 — body=%s", w.Code, w.Body.String())
	}
}

// TestAPIv1ReposUnauthenticated is the /repos-shaped sibling of
// TestAPIv1Unauthenticated: the section endpoints must return 401 without a
// session cookie or a bearer token.
func TestAPIv1ReposUnauthenticated(t *testing.T) {
	s, _ := newTestServerWithConfigDB(t)
	endpoints := []struct{ method, path string }{
		{http.MethodGet, "/api/v1/repos"},
		{http.MethodPost, "/api/v1/repos"},
		{http.MethodGet, "/api/v1/repos/demo"},
		{http.MethodDelete, "/api/v1/repos/demo"},
		{http.MethodPatch, "/api/v1/repos/demo/identity"},
		{http.MethodPatch, "/api/v1/repos/demo/alerts"},
		{http.MethodPatch, "/api/v1/repos/demo/infra"},
		{http.MethodGet, "/api/v1/repos/demo/acpx-config"},
		{http.MethodPatch, "/api/v1/repos/demo/acpx-config"},
		{http.MethodPatch, "/api/v1/repos/demo/webhook"},
	}
	for _, e := range endpoints {
		t.Run(e.method+" "+e.path, func(t *testing.T) {
			req := httptest.NewRequest(e.method, e.path, nil)
			w := httptest.NewRecorder()
			s.ServeHTTP(w, req)
			if w.Code != http.StatusUnauthorized {
				t.Errorf("status %d, want 401 — body=%s", w.Code, w.Body.String())
			}
		})
	}
}

// createRepoBody returns a JSON body ready to POST /api/v1/repos with. The
// name is parameterised so tests can create several rows without collisions.
func createRepoBody(name string) string {
	return `{
		"name": "` + name + `",
		"identity": {
			"repoURL": "https://example.com/x/` + name + `",
			"usernames": ["alice"],
			"botUsernames": [],
			"botUsername": "",
			"exclusionLabels": []
		},
		"alerts": {
			"idleAlertWindowSeconds": 21600,
			"stuckAlertWindowSeconds": 1800,
			"supervisorNotifyURLs": []
		},
		"infra": {
			"workerImage": "",
			"devcontainer": false
		},
		"webhookSecret": "0123456789abcdef0"
	}`
}

// TestAPIv1CreateRepo is the acceptance test called out in the issue: POST a
// new repo, then confirm the tick engine would see it via the same
// *configdb.Store the daemon reads. Seeds the built-in plan/code prompts by
// default so Repo.Validate is happy with a fresh row out of the box.
func TestAPIv1CreateRepo(t *testing.T) {
	s, store := newTestServerWithConfigDB(t)
	w := authedAPI(t, s, http.MethodPost, "/api/v1/repos", createRepoBody("fresh"))
	if w.Code != http.StatusCreated {
		t.Fatalf("status %d, want 201 — body=%s", w.Code, w.Body.String())
	}
	var got apiv1.RepoConfigView
	decode(t, w, &got)
	if got.Name != "fresh" {
		t.Errorf("Name = %q, want %q", got.Name, "fresh")
	}
	if got.Identity.RepoURL != "https://example.com/x/fresh" {
		t.Errorf("Identity.RepoURL = %q", got.Identity.RepoURL)
	}
	if !got.Webhook.WebhookSecretSet {
		t.Errorf("Webhook.WebhookSecretSet = false, want true")
	}
	// The plaintext secret must not leak through the create response either.
	if strings.Contains(w.Body.String(), "0123456789abcdef0") {
		t.Errorf("POST response leaked plaintext webhook secret: %s", w.Body.String())
	}
	// Confirm the tick engine would see the row via the same store the
	// daemon reads. Default seeding means both plan and code prompts land as
	// builtin rows on the fresh repo.
	repo, err := store.LoadOne(context.Background(), "fresh")
	if err != nil {
		t.Fatalf("LoadOne: %v", err)
	}
	if len(repo.Prompts) != len(config.DefaultNames) {
		t.Errorf("Prompts count = %d, want %d (default seeding)", len(repo.Prompts), len(config.DefaultNames))
	}
	for _, name := range config.DefaultNames {
		if !repo.Builtin[name] {
			t.Errorf("Builtin[%q] = false, want true for a default-seeded prompt", name)
		}
	}
	// A create body that omits acpxConfig must still land a tickable repo: the
	// built-in default is seeded so the tick engine never rejects the row for a
	// missing acpx-config (issue #969).
	if repo.AcpxConfigYAML != config.DefaultAcpxConfigYAML {
		t.Errorf("AcpxConfigYAML = %q, want the seeded default %q", repo.AcpxConfigYAML, config.DefaultAcpxConfigYAML)
	}
}

// TestAPIv1CreateRepoStoresAcpxConfig pins that an acpx-config supplied in the
// create body is persisted verbatim so the operator's own agent config reaches
// the tick engine, not the default (issue #969).
func TestAPIv1CreateRepoStoresAcpxConfig(t *testing.T) {
	s, store := newTestServerWithConfigDB(t)
	const custom = "agent: codex\nglobalArgs:\n  - --approve-all\n"
	body := `{
		"name": "with-acpx",
		"identity": {"repoURL": "https://example.com/x/y", "usernames": ["alice"], "botUsernames": [], "botUsername": "", "exclusionLabels": []},
		"alerts": {"idleAlertWindowSeconds": 0, "stuckAlertWindowSeconds": 0, "supervisorNotifyURLs": []},
		"infra": {"workerImage": "", "devcontainer": false},
		"acpxConfig": "agent: codex\nglobalArgs:\n  - --approve-all\n"
	}`
	w := authedAPI(t, s, http.MethodPost, "/api/v1/repos", body)
	if w.Code != http.StatusCreated {
		t.Fatalf("status %d, want 201 — body=%s", w.Code, w.Body.String())
	}
	repo, err := store.LoadOne(context.Background(), "with-acpx")
	if err != nil {
		t.Fatalf("LoadOne: %v", err)
	}
	if repo.AcpxConfigYAML != custom {
		t.Errorf("AcpxConfigYAML = %q, want the supplied %q", repo.AcpxConfigYAML, custom)
	}
}

// TestAPIv1CreateRepoRejectsUnparseableAcpxConfig pins the 400 branch for an
// acpx-config that agent.ParseConfig cannot decode: the failure lands on the
// create request the operator can act on, not silently in the tick loop every
// --interval (issue #969).
func TestAPIv1CreateRepoRejectsUnparseableAcpxConfig(t *testing.T) {
	s, store := newTestServerWithConfigDB(t)
	body := `{
		"name": "bad-acpx",
		"identity": {"repoURL": "https://example.com/x/y", "usernames": ["alice"], "botUsernames": [], "botUsername": "", "exclusionLabels": []},
		"alerts": {"idleAlertWindowSeconds": 0, "stuckAlertWindowSeconds": 0, "supervisorNotifyURLs": []},
		"infra": {"workerImage": "", "devcontainer": false},
		"acpxConfig": "agent: claude\n  bad: [unclosed"
	}`
	w := authedAPI(t, s, http.MethodPost, "/api/v1/repos", body)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400 — body=%s", w.Code, w.Body.String())
	}
	if _, err := store.LoadOne(context.Background(), "bad-acpx"); !errors.Is(err, configdb.ErrNotFound) {
		t.Errorf("rejected create leaked a row: LoadOne err=%v", err)
	}
}

// TestAPIv1CreateRepoDuplicate pins the 409 path: creating a repo with a name
// that already exists must NOT clobber the existing row, so a mistyped name
// on retry does not silently trash a live loop.
func TestAPIv1CreateRepoDuplicate(t *testing.T) {
	s, store := newTestServerWithConfigDB(t)
	// The demo repo is seeded in newTestServerWithConfigDB; use its name.
	w := authedAPI(t, s, http.MethodPost, "/api/v1/repos", createRepoBody("demo"))
	if w.Code != http.StatusConflict {
		t.Fatalf("status %d, want 409 — body=%s", w.Code, w.Body.String())
	}
	// The pre-existing "demo" row must still hold its original values.
	repo, err := store.LoadOne(context.Background(), "demo")
	if err != nil {
		t.Fatalf("LoadOne: %v", err)
	}
	if repo.Config.RepoURL != "https://example.com/x/y" {
		t.Errorf("existing repo was clobbered by a duplicate POST: RepoURL=%q",
			repo.Config.RepoURL)
	}
}

// TestAPIv1CreateRepoRejectsInvalid pins the 400 branch for repos that fail
// Config.Validate — an empty usernames allowlist here.
func TestAPIv1CreateRepoRejectsInvalid(t *testing.T) {
	s, store := newTestServerWithConfigDB(t)
	body := `{
		"name": "bad",
		"identity": {
			"repoURL": "https://example.com/x/y",
			"usernames": [],
			"botUsernames": [],
			"botUsername": "",
			"exclusionLabels": []
		},
		"alerts": {"idleAlertWindowSeconds": 0, "stuckAlertWindowSeconds": 0, "supervisorNotifyURLs": []},
		"infra": {"workerImage": "", "devcontainer": false}
	}`
	w := authedAPI(t, s, http.MethodPost, "/api/v1/repos", body)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400 — body=%s", w.Code, w.Body.String())
	}
	// A failed create must not leave the row behind.
	if _, err := store.LoadOne(context.Background(), "bad"); !errors.Is(err, configdb.ErrNotFound) {
		t.Errorf("failed CreateRepo leaked a row: LoadOne err=%v", err)
	}
}

// TestAPIv1CreateRepoMissingName pins the 400 for the "name is required"
// pre-condition. Every other field is fine so only the missing name matters.
func TestAPIv1CreateRepoMissingName(t *testing.T) {
	s, _ := newTestServerWithConfigDB(t)
	body := `{
		"name": "",
		"identity": {"repoURL": "https://example.com/x/y", "usernames": ["alice"], "botUsernames": [], "botUsername": "", "exclusionLabels": []},
		"alerts": {"idleAlertWindowSeconds": 0, "stuckAlertWindowSeconds": 0, "supervisorNotifyURLs": []},
		"infra": {"workerImage": "", "devcontainer": false}
	}`
	w := authedAPI(t, s, http.MethodPost, "/api/v1/repos", body)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400 — body=%s", w.Code, w.Body.String())
	}
}

// TestAPIv1CreateRepoMalformedJSON asserts that a bad body surfaces as 400
// rather than crashing the handler.
func TestAPIv1CreateRepoMalformedJSON(t *testing.T) {
	s, _ := newTestServerWithConfigDB(t)
	w := authedAPI(t, s, http.MethodPost, "/api/v1/repos", "not json")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400 — body=%s", w.Code, w.Body.String())
	}
}

// TestAPIv1CreateRepoOptOutOfDefaultPrompts covers the `seedDefaultPrompts:
// false` escape hatch: no prompts are seeded, so Repo.Validate rejects the
// row — the operator is expected to supply prompts via a separate call.
func TestAPIv1CreateRepoOptOutOfDefaultPrompts(t *testing.T) {
	s, store := newTestServerWithConfigDB(t)
	body := `{
		"name": "no-defaults",
		"identity": {"repoURL": "https://example.com/x/y", "usernames": ["alice"], "botUsernames": [], "botUsername": "", "exclusionLabels": []},
		"alerts": {"idleAlertWindowSeconds": 0, "stuckAlertWindowSeconds": 0, "supervisorNotifyURLs": []},
		"infra": {"workerImage": "", "devcontainer": false},
		"seedDefaultPrompts": false
	}`
	w := authedAPI(t, s, http.MethodPost, "/api/v1/repos", body)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400 (no prompts → Repo.Validate fails) — body=%s", w.Code, w.Body.String())
	}
	if _, err := store.LoadOne(context.Background(), "no-defaults"); !errors.Is(err, configdb.ErrNotFound) {
		t.Errorf("rejected create leaked a row: LoadOne err=%v", err)
	}
}

// TestAPIv1CreateRepoRunsOnboarder pins that the injected RepoOnboarder is
// invoked with the freshly-persisted repo, and its success leaves the row in
// place for the tick engine.
func TestAPIv1CreateRepoRunsOnboarder(t *testing.T) {
	s, store := newTestServerWithConfigDB(t)
	var calls atomic.Int32
	var sawName string
	s.cfg.RepoOnboarder = func(_ context.Context, repo *config.Repo, _ string) error {
		calls.Add(1)
		sawName = repo.Name
		return nil
	}
	w := authedAPI(t, s, http.MethodPost, "/api/v1/repos", createRepoBody("with-onboard"))
	if w.Code != http.StatusCreated {
		t.Fatalf("status %d, want 201 — body=%s", w.Code, w.Body.String())
	}
	if calls.Load() != 1 {
		t.Errorf("RepoOnboarder call count = %d, want 1", calls.Load())
	}
	if sawName != "with-onboard" {
		t.Errorf("RepoOnboarder saw name = %q, want %q", sawName, "with-onboard")
	}
	if _, err := store.LoadOne(context.Background(), "with-onboard"); err != nil {
		t.Errorf("row absent after successful onboarding: %v", err)
	}
}

// TestAPIv1CreateRepoOnboarderReceivesUserForgeToken pins the issue #883
// wiring: when the caller has a forge identity connected, the onboarder
// receives the decrypted PAT so it can invite the bot as a collaborator on
// the just-created repo. A caller with no identity connected must see the
// onboarder called with an empty token — the invite step is a hint, never a
// requirement.
func TestAPIv1CreateRepoOnboarderReceivesUserForgeToken(t *testing.T) {
	s, _ := newTestServerWithConfigDB(t)
	key := make([]byte, storepkg.EncryptionKeyBytes)
	for i := range key {
		key[i] = byte(i)
	}
	s.cfg.TokenEncKey = key
	const plaintext = "ghp_from_the_user_ui"
	enc, err := storepkg.EncryptToken(key, plaintext)
	if err != nil {
		t.Fatalf("EncryptToken: %v", err)
	}
	if err := s.cfg.Store.PutForgeIdentity(&storepkg.ForgeIdentity{
		Username: "alice",
		Provider: storepkg.ForgeProviderGitHub,
		Domain:   "github.com",
		Login:    "guettli",
		TokenEnc: enc,
	}); err != nil {
		t.Fatalf("PutForgeIdentity: %v", err)
	}

	gotTokens := make(chan string, 2)
	s.cfg.RepoOnboarder = func(_ context.Context, _ *config.Repo, userToken string) error {
		gotTokens <- userToken
		return nil
	}

	// Alice is connected → the onboarder must receive her decrypted PAT.
	w := authedAPIAs(t, s, "alice", http.MethodPost, "/api/v1/repos", createRepoBody("with-token"))
	if w.Code != http.StatusCreated {
		t.Fatalf("status %d — body=%s", w.Code, w.Body.String())
	}
	select {
	case got := <-gotTokens:
		if got != plaintext {
			t.Errorf("onboarder saw userToken = %q, want %q", got, plaintext)
		}
	default:
		t.Fatal("onboarder was not called")
	}

	// bob is signed in but has no forge identity → the onboarder must be
	// called with an empty token.
	id, _ := storepkg.NewUserHandle()
	if err := s.cfg.Store.SaveUser(&storepkg.User{ID: id, Name: "bob", DisplayName: "Bob", CreatedAt: s.now()}); err != nil {
		t.Fatal(err)
	}
	w = authedAPIAs(t, s, "bob", http.MethodPost, "/api/v1/repos", createRepoBody("with-anon"))
	if w.Code != http.StatusCreated {
		t.Fatalf("status %d — body=%s", w.Code, w.Body.String())
	}
	select {
	case got := <-gotTokens:
		if got != "" {
			t.Errorf("onboarder saw userToken = %q, want empty for a user with no forge identity", got)
		}
	default:
		t.Fatal("onboarder was not called for the anon case")
	}
}

// TestAPIv1CreateRepoOnboarderRollsBack pins the "no silent partial setup"
// clause: an onboarding failure MUST roll the just-persisted row back so a
// retry starts clean instead of tripping over a duplicate name.
func TestAPIv1CreateRepoOnboarderRollsBack(t *testing.T) {
	s, store := newTestServerWithConfigDB(t)
	s.cfg.RepoOnboarder = func(_ context.Context, _ *config.Repo, _ string) error {
		return errors.New("simulated: forge token has no admin:repo_hook scope")
	}
	w := authedAPI(t, s, http.MethodPost, "/api/v1/repos", createRepoBody("rollback"))
	if w.Code != http.StatusBadGateway {
		t.Fatalf("status %d, want 502 — body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "admin:repo_hook") {
		t.Errorf("502 body missing actionable error text: %s", w.Body.String())
	}
	// The row must be gone so the operator's retry does not hit a 409.
	if _, err := store.LoadOne(context.Background(), "rollback"); !errors.Is(err, configdb.ErrNotFound) {
		t.Errorf("row survived a failed onboarding: LoadOne err=%v", err)
	}
}

// TestAPIv1DeleteRepo is the acceptance test called out in the issue: DELETE
// the seeded repo, then confirm both GET /api/v1/repos/{name} returns 404 and
// LoadAll no longer lists it — proving the tick engine will observe the row
// gone on the next tick without any reload dance.
func TestAPIv1DeleteRepo(t *testing.T) {
	s, store := newTestServerWithConfigDB(t)
	w := authedAPI(t, s, http.MethodDelete, "/api/v1/repos/demo", "")
	if w.Code != http.StatusNoContent {
		t.Fatalf("status %d, want 204 — body=%s", w.Code, w.Body.String())
	}
	if w.Body.Len() != 0 {
		t.Errorf("204 response body = %q, want empty", w.Body.String())
	}
	// Follow-up GET must 404 so a subsequent client operation surfaces the
	// missing row instead of returning stale state.
	w = authedAPI(t, s, http.MethodGet, "/api/v1/repos/demo", "")
	if w.Code != http.StatusNotFound {
		t.Fatalf("post-delete GET status = %d, want 404 — body=%s", w.Code, w.Body.String())
	}
	// LoadAll (the same call the tick engine uses) must not list the repo.
	repos, err := store.LoadAll(context.Background())
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	if len(repos) != 0 {
		t.Errorf("LoadAll returned %d repos after delete, want 0", len(repos))
	}
}

// TestAPIv1DeleteRepoNotFound pins the "unknown name" branch: DeleteRepo in
// the store is idempotent, so the handler must load-first and return 404
// rather than silently returning 204 on a typo.
func TestAPIv1DeleteRepoNotFound(t *testing.T) {
	s, _ := newTestServerWithConfigDB(t)
	w := authedAPI(t, s, http.MethodDelete, "/api/v1/repos/nope", "")
	if w.Code != http.StatusNotFound {
		t.Fatalf("status %d, want 404 — body=%s", w.Code, w.Body.String())
	}
}

// TestAPIv1DeleteRepoRunsOffboarder pins that a wired offboarder is invoked
// with the just-deleted repo — the daemon uses it to uninstall the forge
// webhook so deliveries stop hitting the daemon after decommission.
func TestAPIv1DeleteRepoRunsOffboarder(t *testing.T) {
	s, _ := newTestServerWithConfigDB(t)
	var calls atomic.Int32
	var sawName string
	s.cfg.RepoOffboarder = func(_ context.Context, repo *config.Repo) error {
		calls.Add(1)
		sawName = repo.Name
		return nil
	}
	w := authedAPI(t, s, http.MethodDelete, "/api/v1/repos/demo", "")
	if w.Code != http.StatusNoContent {
		t.Fatalf("status %d, want 204 — body=%s", w.Code, w.Body.String())
	}
	if calls.Load() != 1 {
		t.Errorf("RepoOffboarder call count = %d, want 1", calls.Load())
	}
	if sawName != "demo" {
		t.Errorf("RepoOffboarder saw name = %q, want %q", sawName, "demo")
	}
}

// TestAPIv1ListKnownUsernames seeds two repos on the same forge base (plus a
// third on a different one) and asserts the endpoint returns the sorted,
// de-duplicated union of their `usernames` and `botUsernames`. The Add-repo
// picker is the caller — a preselectable checklist that removes the "typo →
// attacker owns that login" hole called out by issue #885.
func TestAPIv1ListKnownUsernames(t *testing.T) {
	s, store := newTestServerWithConfigDB(t)
	// Second repo on the same forge base as the seeded "demo" row so the
	// union has something to aggregate. Deliberately overlaps "alice" so the
	// endpoint's de-duplication is exercised.
	repo := &config.Repo{
		Name: "sibling",
		Dir:  "/tmp/sibling",
		Config: &config.Config{
			RepoURL:          "https://example.com/z/w",
			Usernames:        []string{"alice", "charlie"},
			BotUsernames:     []string{"gitea-actions", "renovate[bot]"},
			BotUsername:      "agentloop-bot",
			HeadBranch:       config.DefaultHeadBranch,
			RateLimitWindow:  config.DefaultRateLimitWindow,
			RateLimitMax:     config.DefaultRateLimitMax,
			DefaultPrompts:   true,
			IdleAlertWindow:  config.DefaultIdleAlertWindow,
			StuckAlertWindow: config.DefaultStuckAlertWindow,
			WebhookSecret:    "0123456789abcdef0",
		},
		Prompts: []*config.Prompt{demoPlanPrompt()},
		Builtin: map[string]bool{},
	}
	if err := store.UpsertRepo(context.Background(), repo); err != nil {
		t.Fatalf("seed sibling: %v", err)
	}
	// Third repo on a different host — must be excluded from the union.
	other := &config.Repo{
		Name: "elsewhere",
		Dir:  "/tmp/elsewhere",
		Config: &config.Config{
			RepoURL:          "https://gitea.example.org/team/proj",
			Usernames:        []string{"dave"},
			BotUsernames:     []string{"dave-bot"},
			BotUsername:      "agentloop-bot",
			HeadBranch:       config.DefaultHeadBranch,
			RateLimitWindow:  config.DefaultRateLimitWindow,
			RateLimitMax:     config.DefaultRateLimitMax,
			DefaultPrompts:   true,
			IdleAlertWindow:  config.DefaultIdleAlertWindow,
			StuckAlertWindow: config.DefaultStuckAlertWindow,
			WebhookSecret:    "0123456789abcdef0",
		},
		Prompts: []*config.Prompt{demoPlanPrompt()},
		Builtin: map[string]bool{},
	}
	if err := store.UpsertRepo(context.Background(), other); err != nil {
		t.Fatalf("seed elsewhere: %v", err)
	}

	w := authedAPI(t, s, http.MethodGet,
		"/api/v1/known-usernames?repoURL=https%3A%2F%2Fexample.com%2Fnew%2Frepo", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	var got apiv1.KnownUsernamesView
	decode(t, w, &got)
	if got.ForgeBase != "example.com" {
		t.Errorf("ForgeBase = %q, want %q", got.ForgeBase, "example.com")
	}
	// alice comes from both demo and sibling → de-duplicated; charlie only
	// from sibling; dave excluded because it is on a different host.
	wantHumans := []string{"alice", "charlie"}
	if !equalStrings(got.Usernames, wantHumans) {
		t.Errorf("Usernames = %v, want %v", got.Usernames, wantHumans)
	}
	wantBots := []string{"gitea-actions", "renovate[bot]"}
	if !equalStrings(got.BotUsernames, wantBots) {
		t.Errorf("BotUsernames = %v, want %v", got.BotUsernames, wantBots)
	}
}

// TestAPIv1ListKnownUsernamesEmptyForNewForge pins the empty-result branch:
// hitting a forge base with no configured repos returns an empty list rather
// than a 404, so the picker can render "no known users yet" without special-
// casing the status code.
func TestAPIv1ListKnownUsernamesEmptyForNewForge(t *testing.T) {
	s, _ := newTestServerWithConfigDB(t)
	w := authedAPI(t, s, http.MethodGet,
		"/api/v1/known-usernames?repoURL=https%3A%2F%2Fbrand-new.example%2Fx%2Fy", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	var got apiv1.KnownUsernamesView
	decode(t, w, &got)
	if got.ForgeBase != "brand-new.example" {
		t.Errorf("ForgeBase = %q", got.ForgeBase)
	}
	if len(got.Usernames) != 0 || len(got.BotUsernames) != 0 {
		t.Errorf("expected empty lists, got Usernames=%v BotUsernames=%v",
			got.Usernames, got.BotUsernames)
	}
}

// TestAPIv1ListKnownUsernamesBadURL pins the 400 for a repoURL without a host —
// the SPA already refuses to fetch in that case, but the server must reject
// hand-crafted requests loudly.
func TestAPIv1ListKnownUsernamesBadURL(t *testing.T) {
	s, _ := newTestServerWithConfigDB(t)
	w := authedAPI(t, s, http.MethodGet,
		"/api/v1/known-usernames?repoURL=not-a-url", "")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400 — body=%s", w.Code, w.Body.String())
	}
}

// TestAPIv1ListKnownUsernamesConfigDBUnavailable pins the daemon-not-configured
// branch: same 503 + code as every other /repos endpoint so the SPA hides
// the picker instead of surfacing a broken button.
func TestAPIv1ListKnownUsernamesConfigDBUnavailable(t *testing.T) {
	s, _ := newTestServer(t)
	w := authedAPI(t, s, http.MethodGet,
		"/api/v1/known-usernames?repoURL=https%3A%2F%2Fexample.com%2Fx%2Fy", "")
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %d, want 503 — body=%s", w.Code, w.Body.String())
	}
	var e apiv1.Error
	decode(t, w, &e)
	if e.Code == nil || *e.Code != errCodeConfigDBNotConfigured {
		t.Errorf("Error.Code = %v, want %q", e.Code, errCodeConfigDBNotConfigured)
	}
}

// TestAPIv1ListKnownUsernamesUnauthenticated is the missing-cookie/token
// sibling of the other /repos unauthenticated tests.
func TestAPIv1ListKnownUsernamesUnauthenticated(t *testing.T) {
	s, _ := newTestServerWithConfigDB(t)
	req := httptest.NewRequest(http.MethodGet,
		"/api/v1/known-usernames?repoURL=https%3A%2F%2Fexample.com%2Fx%2Fy", nil)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Errorf("status %d, want 401 — body=%s", w.Code, w.Body.String())
	}
}

// equalStrings compares two string slices element-wise. Kept local to the
// repos test file so the helper stays adjacent to its only consumers.
func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestAPIv1DeleteRepoOffboarderErrorNonFatal pins the log-and-continue clause:
// a webhook-cleanup failure MUST NOT fail the delete, or the operator ends
// up unable to decommission a repo whose forge token has already been
// revoked. The row must be gone regardless of what the offboarder returned.
func TestAPIv1DeleteRepoOffboarderErrorNonFatal(t *testing.T) {
	s, store := newTestServerWithConfigDB(t)
	s.cfg.RepoOffboarder = func(_ context.Context, _ *config.Repo) error {
		return errors.New("simulated: forge token revoked, HTTP 401 on hooks API")
	}
	w := authedAPI(t, s, http.MethodDelete, "/api/v1/repos/demo", "")
	if w.Code != http.StatusNoContent {
		t.Fatalf("status %d, want 204 (offboarder error must be swallowed) — body=%s",
			w.Code, w.Body.String())
	}
	if _, err := store.LoadOne(context.Background(), "demo"); !errors.Is(err, configdb.ErrNotFound) {
		t.Errorf("row survived DELETE even though offboarder failed: LoadOne err=%v", err)
	}
}

// The acpx-config is the only place `tools:` can be declared, and until this
// endpoint existed it could only be set at repo creation — so a per-prompt
// tool: could not be configured on any existing loop (issue #1373).
func TestAPIv1UpdateRepoAcpxConfig(t *testing.T) {
	s, store := newTestServerWithConfigDB(t)
	yaml := "agent: claude\nglobalArgs: [--approve-all]\n" +
		"tools:\n  - {name: gemini, label: ai/gemini, agent: gemini}\n"
	body, err := json.Marshal(apiv1.RepoAcpxConfigUpdate{AcpxConfig: yaml})
	if err != nil {
		t.Fatal(err)
	}
	w := authedAPI(t, s, http.MethodPatch, "/api/v1/repos/demo/acpx-config", string(body))
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	repo, err := store.LoadOne(context.Background(), "demo")
	if err != nil {
		t.Fatalf("LoadOne: %v", err)
	}
	if repo.AcpxConfigYAML != yaml {
		t.Errorf("stored acpx-config = %q, want %q", repo.AcpxConfigYAML, yaml)
	}
}

// An unparseable config is a 400 with the parse error, and nothing is stored:
// the tick engine would otherwise refuse the repo on the next tick with no
// clue where the bad edit came from.
func TestAPIv1UpdateRepoAcpxConfigRejectsBadYAML(t *testing.T) {
	s, store := newTestServerWithConfigDB(t)
	before, err := store.LoadOne(context.Background(), "demo")
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", "   ", "agent: [unclosed\n", "notAField: x\n"} {
		body, err := json.Marshal(apiv1.RepoAcpxConfigUpdate{AcpxConfig: bad})
		if err != nil {
			t.Fatal(err)
		}
		w := authedAPI(t, s, http.MethodPatch, "/api/v1/repos/demo/acpx-config", string(body))
		if w.Code != http.StatusBadRequest {
			t.Errorf("acpxConfig %q: status %d, want 400 (body=%s)", bad, w.Code, w.Body.String())
		}
	}
	after, err := store.LoadOne(context.Background(), "demo")
	if err != nil {
		t.Fatal(err)
	}
	if after.AcpxConfigYAML != before.AcpxConfigYAML {
		t.Errorf("a rejected edit must not be stored: %q", after.AcpxConfigYAML)
	}
}

// The acpx-config is readable on its own write-scoped endpoint so the Web UI
// can edit it in place; it stays out of RepoConfigView deliberately.
func TestAPIv1GetRepoAcpxConfig(t *testing.T) {
	s, _ := newTestServerWithConfigDB(t)
	yaml := "agent: claude\ntools:\n  - {name: gemini, label: ai/gemini, agent: gemini}\n"
	body, err := json.Marshal(apiv1.RepoAcpxConfigUpdate{AcpxConfig: yaml})
	if err != nil {
		t.Fatal(err)
	}
	if w := authedAPI(t, s, http.MethodPatch, "/api/v1/repos/demo/acpx-config", string(body)); w.Code != http.StatusOK {
		t.Fatalf("seed PATCH: status %d, body=%s", w.Code, w.Body.String())
	}

	w := authedAPI(t, s, http.MethodGet, "/api/v1/repos/demo/acpx-config", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	var got apiv1.RepoAcpxConfigView
	decode(t, w, &got)
	if got.AcpxConfig != yaml {
		t.Errorf("acpxConfig = %q, want %q", got.AcpxConfig, yaml)
	}

	// The general repo read must not carry it: that endpoint is reachable with
	// a read-only token.
	wr := authedAPI(t, s, http.MethodGet, "/api/v1/repos/demo", "")
	if strings.Contains(wr.Body.String(), "acpxConfig") {
		t.Errorf("GET /repos/{name} must not expose acpxConfig: %s", wr.Body.String())
	}
}
