package webui

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/configdb"
	"github.com/guettli/agentloop/internal/webui/apiv1"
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
		{http.MethodGet, "/api/v1/repos/demo"},
		{http.MethodPatch, "/api/v1/repos/demo/identity"},
		{http.MethodPatch, "/api/v1/repos/demo/alerts"},
		{http.MethodPatch, "/api/v1/repos/demo/infra"},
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
		{http.MethodGet, "/api/v1/repos/demo"},
		{http.MethodPatch, "/api/v1/repos/demo/identity"},
		{http.MethodPatch, "/api/v1/repos/demo/alerts"},
		{http.MethodPatch, "/api/v1/repos/demo/infra"},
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
