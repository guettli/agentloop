package webui

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/webui/apiv1"
)

// promptUpdateJSON builds a PUT body against the "plan" prompt using the same
// labels the seed uses, so a happy-path PUT only exercises the fields the
// specific test wants to observe.
func promptUpdateJSON(body string) string {
	b, _ := json.Marshal(apiv1.PromptUpdate{
		InputLabel:                  "loop/plan",
		InProcessLabel:              "loop/plan-in-process",
		OutputLabel:                 "loop/plan-done",
		OpenOnly:                    true,
		Concurrency:                 int32(config.DefaultConcurrency),
		TimeoutSeconds:              int64(config.DefaultTimeout / time.Second),
		MaxRestarts:                 int32(config.DefaultMaxRestarts),
		MaxInfraRetries:             int32(config.DefaultMaxInfraRetries),
		MaxTimeouts:                 int32(config.DefaultMaxTimeouts),
		MaxCIFixes:                  int32(config.DefaultMaxCIFixes),
		CiPendingTimeoutSeconds:     int64(config.DefaultCIPendingTimeout / time.Second),
		MaxIssueUpdates:             int32(config.DefaultMaxIssueUpdates),
		MaxPRFeedback:               int32(config.DefaultMaxPRFeedback),
		MergeMethod:                 apiv1.PromptUpdateMergeMethod(config.DefaultMergeMethod),
		MaxConflictFixes:            int32(config.DefaultMaxConflictFixes),
		MergeFixConcurrency:         int32(config.DefaultMergeFixConcurrency),
		MaxUnknownMergeabilityPolls: int32(config.DefaultMaxUnknownMergeabilityPolls),
		Routes:                      map[string]string{},
		Body:                        body,
	})
	return string(b)
}

// TestAPIv1ListRepoPrompts covers the read-side end-to-end: the demo repo's
// seeded plan prompt round-trips through GET /api/v1/repos/demo/prompts.
func TestAPIv1ListRepoPrompts(t *testing.T) {
	s, _ := newTestServerWithConfigDB(t)
	w := authedAPI(t, s, http.MethodGet, "/api/v1/repos/demo/prompts", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	var got []apiv1.PromptView
	decode(t, w, &got)
	if len(got) != 1 {
		t.Fatalf("len(prompts) = %d, want 1", len(got))
	}
	if got[0].Name != "plan" {
		t.Errorf("Name = %q, want %q", got[0].Name, "plan")
	}
	if got[0].Body != "# Plan" {
		t.Errorf("Body = %q, want %q", got[0].Body, "# Plan")
	}
	if got[0].Builtin {
		t.Errorf("Builtin = true, want false (seeded as user override)")
	}
	if got[0].Routes == nil {
		t.Errorf("Routes = nil, want empty map (required by the OpenAPI schema)")
	}
}

// TestAPIv1GetRepoPrompt exercises the single-prompt read.
func TestAPIv1GetRepoPrompt(t *testing.T) {
	s, _ := newTestServerWithConfigDB(t)
	w := authedAPI(t, s, http.MethodGet, "/api/v1/repos/demo/prompts/plan", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	var got apiv1.PromptView
	decode(t, w, &got)
	if got.Name != "plan" || got.InputLabel != "loop/plan" {
		t.Errorf("view mismatch: %+v", got)
	}
}

// TestAPIv1GetRepoPromptNotFound pins the 404 branch for a missing prompt on a
// present repo.
func TestAPIv1GetRepoPromptNotFound(t *testing.T) {
	s, _ := newTestServerWithConfigDB(t)
	w := authedAPI(t, s, http.MethodGet, "/api/v1/repos/demo/prompts/ghost", "")
	if w.Code != http.StatusNotFound {
		t.Fatalf("status %d, want 404 — body=%s", w.Code, w.Body.String())
	}
}

// TestAPIv1UpdateRepoPromptBody is the acceptance test: PATCH-style edit the
// markdown body via the API, then confirm the change is visible through the
// same *configdb.Store the tick engine reads — no reload dance.
func TestAPIv1UpdateRepoPromptBody(t *testing.T) {
	s, store := newTestServerWithConfigDB(t)
	body := promptUpdateJSON("# Plan\n\nRewrite the plan.")
	w := authedAPI(t, s, http.MethodPut, "/api/v1/repos/demo/prompts/plan", body)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	var got apiv1.PromptView
	decode(t, w, &got)
	if got.Body != "# Plan\n\nRewrite the plan." {
		t.Errorf("Body = %q", got.Body)
	}
	if got.Builtin {
		t.Errorf("Builtin = true after PUT, want false (writes always mark user override)")
	}
	repo, err := store.LoadOne(context.Background(), "demo")
	if err != nil {
		t.Fatalf("LoadOne: %v", err)
	}
	var found *config.Prompt
	for _, p := range repo.Prompts {
		if p.Name == "plan" {
			found = p
		}
	}
	if found == nil || found.Body != "# Plan\n\nRewrite the plan." {
		t.Fatalf("Config.Prompts[plan].Body = %q, want the edited value", func() string {
			if found == nil {
				return "<missing>"
			}
			return found.Body
		}())
	}
	if repo.Builtin["plan"] {
		t.Errorf("Builtin[plan] = true after PUT, want false")
	}
}

// TestAPIv1UpdateRepoPromptRoutes covers editing the front-matter routes
// map: the round-trip must preserve entries and remove any route the caller
// omits.
func TestAPIv1UpdateRepoPromptRoutes(t *testing.T) {
	s, store := newTestServerWithConfigDB(t)
	upd := apiv1.PromptUpdate{}
	if err := json.Unmarshal([]byte(promptUpdateJSON("# Plan")), &upd); err != nil {
		t.Fatal(err)
	}
	upd.Routes = map[string]string{
		"escalate": config.SupervisorLabel,
	}
	b, _ := json.Marshal(upd)
	w := authedAPI(t, s, http.MethodPut, "/api/v1/repos/demo/prompts/plan", string(b))
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	var got apiv1.PromptView
	decode(t, w, &got)
	if got.Routes["escalate"] != config.SupervisorLabel {
		t.Errorf("Routes = %v, want escalate -> NeedSupervisor", got.Routes)
	}
	// Reload and confirm the tick engine sees the same map.
	repo, err := store.LoadOne(context.Background(), "demo")
	if err != nil {
		t.Fatalf("LoadOne: %v", err)
	}
	for _, p := range repo.Prompts {
		if p.Name == "plan" && p.Routes["escalate"] != config.SupervisorLabel {
			t.Errorf("Config.Prompts[plan].Routes = %v", p.Routes)
		}
	}
}

// TestAPIv1UpdateRepoPromptRejectsInvalid pins that Prompt.Validate's rules
// surface as a 400 rather than a 500 or a mid-write partial commit.
func TestAPIv1UpdateRepoPromptRejectsInvalid(t *testing.T) {
	s, store := newTestServerWithConfigDB(t)
	upd := apiv1.PromptUpdate{}
	if err := json.Unmarshal([]byte(promptUpdateJSON("")), &upd); err != nil {
		t.Fatal(err)
	}
	// Empty body is rejected by Prompt.Validate.
	upd.Body = ""
	b, _ := json.Marshal(upd)
	w := authedAPI(t, s, http.MethodPut, "/api/v1/repos/demo/prompts/plan", string(b))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400 — body=%s", w.Code, w.Body.String())
	}
	// The rejected write must not corrupt the DB.
	repo, err := store.LoadOne(context.Background(), "demo")
	if err != nil {
		t.Fatalf("LoadOne: %v", err)
	}
	for _, p := range repo.Prompts {
		if p.Name == "plan" && p.Body != "# Plan" {
			t.Errorf("plan body drifted after rejected PUT: %q", p.Body)
		}
	}
}

// TestAPIv1UpdateRepoPromptCreates covers the "PUT on a name that does not
// exist yet" branch: a new prompt row is appended and reads report it back.
func TestAPIv1UpdateRepoPromptCreates(t *testing.T) {
	s, store := newTestServerWithConfigDB(t)
	upd := apiv1.PromptUpdate{}
	if err := json.Unmarshal([]byte(promptUpdateJSON("# Review\n\nDo the review.")), &upd); err != nil {
		t.Fatal(err)
	}
	upd.InputLabel = "loop/review"
	upd.InProcessLabel = "loop/review-in-process"
	upd.OutputLabel = "loop/review-done"
	b, _ := json.Marshal(upd)
	w := authedAPI(t, s, http.MethodPut, "/api/v1/repos/demo/prompts/review", string(b))
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	repo, err := store.LoadOne(context.Background(), "demo")
	if err != nil {
		t.Fatalf("LoadOne: %v", err)
	}
	sort.Slice(repo.Prompts, func(i, j int) bool { return repo.Prompts[i].Name < repo.Prompts[j].Name })
	if len(repo.Prompts) != 2 {
		t.Fatalf("Prompts len = %d, want 2 (plan + review)", len(repo.Prompts))
	}
	if repo.Prompts[1].Name != "review" || repo.Prompts[1].Body != "# Review\n\nDo the review." {
		t.Errorf("new prompt = %+v", repo.Prompts[1])
	}
}

// TestAPIv1DeleteRepoPromptResetsBuiltin exercises the "reset to built-in"
// semantics: DELETE on a name in DefaultNames (plan, code) replaces the row
// with the embedded default and marks it builtin=true.
func TestAPIv1DeleteRepoPromptResetsBuiltin(t *testing.T) {
	s, store := newTestServerWithConfigDB(t)
	// Edit the plan prompt so the reset is observable.
	body := promptUpdateJSON("# Plan\n\nCustom overrride")
	w := authedAPI(t, s, http.MethodPut, "/api/v1/repos/demo/prompts/plan", body)
	if w.Code != http.StatusOK {
		t.Fatalf("PUT seeding: status %d, body=%s", w.Code, w.Body.String())
	}
	// DELETE -> 200 with the embedded default.
	w = authedAPI(t, s, http.MethodDelete, "/api/v1/repos/demo/prompts/plan", "")
	if w.Code != http.StatusOK {
		t.Fatalf("DELETE: status %d, body=%s", w.Code, w.Body.String())
	}
	var got apiv1.PromptView
	decode(t, w, &got)
	if !got.Builtin {
		t.Errorf("Builtin = false after reset, want true")
	}
	// The embedded default's body must not be the overridden one.
	if got.Body == "# Plan\n\nCustom overrride" {
		t.Errorf("Body still equals the override after reset")
	}
	repo, err := store.LoadOne(context.Background(), "demo")
	if err != nil {
		t.Fatalf("LoadOne: %v", err)
	}
	if !repo.Builtin["plan"] {
		t.Errorf("Repo.Builtin[plan] = false, want true after reset")
	}
}

// TestAPIv1DeleteRepoPromptCustomReturns204 covers the custom-prompt branch:
// DELETE removes the row entirely and returns 204.
func TestAPIv1DeleteRepoPromptCustomReturns204(t *testing.T) {
	s, store := newTestServerWithConfigDB(t)
	// Seed a custom prompt so the seed repo has plan (built-in-named) + custom.
	upd := apiv1.PromptUpdate{}
	if err := json.Unmarshal([]byte(promptUpdateJSON("# Extra\n\nExtra body")), &upd); err != nil {
		t.Fatal(err)
	}
	upd.InputLabel = "loop/extra"
	upd.InProcessLabel = "loop/extra-in-process"
	upd.OutputLabel = "loop/extra-done"
	b, _ := json.Marshal(upd)
	w := authedAPI(t, s, http.MethodPut, "/api/v1/repos/demo/prompts/extra", string(b))
	if w.Code != http.StatusOK {
		t.Fatalf("PUT: status %d, body=%s", w.Code, w.Body.String())
	}
	w = authedAPI(t, s, http.MethodDelete, "/api/v1/repos/demo/prompts/extra", "")
	if w.Code != http.StatusNoContent {
		t.Fatalf("DELETE: status %d, want 204 — body=%s", w.Code, w.Body.String())
	}
	repo, err := store.LoadOne(context.Background(), "demo")
	if err != nil {
		t.Fatalf("LoadOne: %v", err)
	}
	for _, p := range repo.Prompts {
		if p.Name == "extra" {
			t.Errorf("custom prompt still present after DELETE")
		}
	}
}

// TestAPIv1DeleteRepoPromptNotFound pins the 404 path for a missing prompt.
func TestAPIv1DeleteRepoPromptNotFound(t *testing.T) {
	s, _ := newTestServerWithConfigDB(t)
	w := authedAPI(t, s, http.MethodDelete, "/api/v1/repos/demo/prompts/ghost", "")
	if w.Code != http.StatusNotFound {
		t.Fatalf("status %d, want 404 — body=%s", w.Code, w.Body.String())
	}
}

// TestAPIv1DeleteRepoPromptLastPromptRejected pins the "no prompts left"
// guard: deleting the only prompt makes the repo invalid, so the write must
// be rejected as a 400 rather than corrupting the DB.
func TestAPIv1DeleteRepoPromptLastPromptRejected(t *testing.T) {
	s, store := newTestServerWithConfigDB(t)
	// Convert the seed's built-in-named plan prompt into a custom name so the
	// DELETE removes the row instead of resetting it.
	// The seed already holds only one prompt named "plan". Rename it to
	// "custom-plan" first so the DELETE targets a non-builtin name.
	repo, err := store.LoadOne(context.Background(), "demo")
	if err != nil {
		t.Fatal(err)
	}
	repo.Prompts[0].Name = "custom-plan"
	repo.Prompts[0].InputLabel = "loop/custom-plan"
	repo.Prompts[0].InProcessLabel = "loop/custom-plan-in-process"
	repo.Prompts[0].OutputLabel = "loop/custom-plan-done"
	repo.Prompts[0].Body = "# Custom"
	if err := store.UpsertRepo(context.Background(), repo); err != nil {
		t.Fatal(err)
	}
	w := authedAPI(t, s, http.MethodDelete, "/api/v1/repos/demo/prompts/custom-plan", "")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400 (repo validate rejects empty prompt set) — body=%s", w.Code, w.Body.String())
	}
	// The prompt must still be there.
	repo, err = store.LoadOne(context.Background(), "demo")
	if err != nil {
		t.Fatal(err)
	}
	if len(repo.Prompts) != 1 || repo.Prompts[0].Name != "custom-plan" {
		t.Errorf("prompt vanished after rejected DELETE: %+v", repo.Prompts)
	}
}

// TestAPIv1PromptsConfigDBUnavailable pins the daemon-not-configured branch
// for the /prompts endpoints: 503 with the machine-readable code.
func TestAPIv1PromptsConfigDBUnavailable(t *testing.T) {
	s, _ := newTestServer(t)
	for _, e := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/repos/demo/prompts"},
		{http.MethodGet, "/api/v1/repos/demo/prompts/plan"},
		{http.MethodPut, "/api/v1/repos/demo/prompts/plan"},
		{http.MethodDelete, "/api/v1/repos/demo/prompts/plan"},
	} {
		t.Run(e.method+" "+e.path, func(t *testing.T) {
			body := "{}"
			if e.method == http.MethodGet || e.method == http.MethodDelete {
				body = ""
			}
			w := authedAPI(t, s, e.method, e.path, body)
			if w.Code != http.StatusServiceUnavailable {
				t.Fatalf("status %d, want 503 — body=%s", w.Code, w.Body.String())
			}
			var apiErr apiv1.Error
			decode(t, w, &apiErr)
			if apiErr.Code == nil || *apiErr.Code != errCodeConfigDBNotConfigured {
				t.Errorf("Error.Code = %v, want %q", apiErr.Code, errCodeConfigDBNotConfigured)
			}
		})
	}
}

// TestAPIv1PromptsUnauthenticated is the auth guard: every /prompts endpoint
// must 401 without a session cookie or bearer token.
func TestAPIv1PromptsUnauthenticated(t *testing.T) {
	s, _ := newTestServerWithConfigDB(t)
	for _, e := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/repos/demo/prompts"},
		{http.MethodGet, "/api/v1/repos/demo/prompts/plan"},
		{http.MethodPut, "/api/v1/repos/demo/prompts/plan"},
		{http.MethodDelete, "/api/v1/repos/demo/prompts/plan"},
	} {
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

// TestAPIv1UpdateRepoPromptMalformedJSON asserts that a bad body surfaces as
// 400 rather than crashing the handler.
func TestAPIv1UpdateRepoPromptMalformedJSON(t *testing.T) {
	s, _ := newTestServerWithConfigDB(t)
	w := authedAPI(t, s, http.MethodPut, "/api/v1/repos/demo/prompts/plan", "not json")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400 — body=%s", w.Code, w.Body.String())
	}
}

// TestAPIv1UpdateRepoPromptOnMissingRepoIs404 guards the ErrNotFound path.
func TestAPIv1UpdateRepoPromptOnMissingRepoIs404(t *testing.T) {
	s, _ := newTestServerWithConfigDB(t)
	body := promptUpdateJSON("# Plan")
	w := authedAPI(t, s, http.MethodPut, "/api/v1/repos/ghost/prompts/plan", body)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status %d, want 404 — body=%s", w.Code, w.Body.String())
	}
}
