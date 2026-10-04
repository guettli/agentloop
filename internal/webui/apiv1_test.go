package webui

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/loop"
	"github.com/guettli/agentloop/internal/meta"
	"github.com/guettli/agentloop/internal/webui/apiv1"
	"github.com/guettli/agentloop/internal/webui/store"
)

// authedAPI sends an authenticated request against the v1 API and returns the
// response recorder. The signed-in user is "alice" unless overridden.
func authedAPI(t *testing.T, s *Server, method, target string, body string) *httptest.ResponseRecorder {
	t.Helper()
	return authedAPIAs(t, s, "alice", method, target, body)
}

func authedAPIAs(t *testing.T, s *Server, user, method, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	sess, err := s.cfg.Store.NewSession(user, time.Hour, s.now())
	if err != nil {
		t.Fatal(err)
	}
	var r *http.Request
	if body == "" {
		r = httptest.NewRequest(method, target, nil)
	} else {
		r = httptest.NewRequest(method, target, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
	}
	r.AddCookie(&http.Cookie{Name: SessionCookie, Value: sess.Token})
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}

// decode is a tiny helper that fails the test if the JSON body cannot be
// unmarshalled into v.
func decode(t *testing.T, w *httptest.ResponseRecorder, v any) {
	t.Helper()
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("Content-Type %q, want application/json — body=%s", ct, w.Body.String())
	}
	if err := json.Unmarshal(w.Body.Bytes(), v); err != nil {
		t.Fatalf("decode: %v — body=%s", err, w.Body.String())
	}
}

// TestAPIv1ListLoops walks the /api/v1/loops endpoint end-to-end and asserts
// the response shape (sorted by name, prompts inlined, repoURL preserved).
func TestAPIv1ListLoops(t *testing.T) {
	s, _ := newTestServer(t)
	w := authedAPI(t, s, http.MethodGet, "/api/v1/loops", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	var got []apiv1.LoopView
	decode(t, w, &got)
	if len(got) != 1 {
		t.Fatalf("len(loops) = %d, want 1; got=%v", len(got), got)
	}
	if got[0].Name != "demo" || got[0].RepoURL != "https://example.com/x/y" {
		t.Errorf("got=%+v", got[0])
	}
	// The default test server does not wire Data.WebhookStatus (there is no
	// live mirror to observe), so WebhookConfigured must default to true
	// with an empty reason — otherwise every serve-mode UI would show a
	// spurious "no webhook" banner (issue #713).
	if !got[0].WebhookConfigured || got[0].WebhookReason != "" {
		t.Errorf("default fixture must report webhookConfigured=true reason=\"\"; got=%+v", got[0])
	}
	// The test loop ships only plan.md but does not opt out of the built-in
	// default prompts — assert that "plan" is among the names rather than
	// pinning the full list to defaults the test does not own.
	var seenPlan bool
	for _, p := range got[0].Prompts {
		if p == "plan" {
			seenPlan = true
		}
	}
	if !seenPlan {
		t.Errorf("plan missing from prompts=%v", got[0].Prompts)
	}
}

// TestAPIv1ListLoopsWebhookStatus proves the WebhookConfigured/WebhookReason
// pair flows straight through from Data.WebhookStatus — the daemon-only
// signal the SPA uses to draw the "no webhook wired" banner (issue #713).
func TestAPIv1ListLoopsWebhookStatus(t *testing.T) {
	s, _ := newTestServer(t)
	// Simulate the daemon's mirrorRegistry.webhookStatusFor reporting
	// "auto-install failed" for this loop.
	s.cfg.Data.WebhookStatus = func(loop string) (bool, string) {
		if loop == "demo" {
			return false, "auto-install failed: 403 admin:repo_hook missing"
		}
		return true, ""
	}
	w := authedAPI(t, s, http.MethodGet, "/api/v1/loops", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	var got []apiv1.LoopView
	decode(t, w, &got)
	if len(got) != 1 {
		t.Fatalf("len(loops)=%d, want 1", len(got))
	}
	if got[0].WebhookConfigured {
		t.Errorf("webhookConfigured=true, want false; got=%+v", got[0])
	}
	if !strings.Contains(got[0].WebhookReason, "auto-install failed") {
		t.Errorf("webhookReason=%q, want the daemon's reason", got[0].WebhookReason)
	}
}

func TestAPIv1Unauthenticated(t *testing.T) {
	s, _ := newTestServer(t)
	endpoints := []struct {
		method, path string
	}{
		{http.MethodGet, "/api/v1/dashboard"},
		{http.MethodGet, "/api/v1/loops"},
		{http.MethodGet, "/api/v1/loops/demo/issues"},
		{http.MethodGet, "/api/v1/loops/demo/issues/1"},
		{http.MethodGet, "/api/v1/loops/demo/issues/1/runs"},
		{http.MethodGet, "/api/v1/loops/demo/issues/1/runs/run-20260101T000000.000000000Z"},
		{http.MethodGet, "/api/v1/loops/demo/issues/1/runs/run-20260101T000000.000000000Z/files/output.json"},
		{http.MethodGet, "/api/v1/stats/runs"},
		{http.MethodGet, "/api/v1/lock"},
		{http.MethodGet, "/api/v1/forge-api/budget"},
		{http.MethodGet, "/api/v1/events"},
		{http.MethodGet, "/api/v1/passkeys"},
		{http.MethodGet, "/api/v1/passkeys/pending"},
		{http.MethodPost, "/api/v1/passkeys/pending/bob/approve"},
		{http.MethodPost, "/api/v1/passkeys/pending/bob/reject"},
		{http.MethodGet, "/api/v1/tokens"},
		{http.MethodPost, "/api/v1/tokens"},
		{http.MethodDelete, "/api/v1/tokens/abc"},
		{http.MethodGet, "/api/v1/me"},
		{http.MethodPut, "/api/v1/me/forge"},
		{http.MethodDelete, "/api/v1/me/forge"},
		{http.MethodPost, "/api/v1/loops/demo/issues/1/transition"},
		{http.MethodPost, "/api/v1/loops/demo/issues/1/urgent"},
		{http.MethodDelete, "/api/v1/loops/demo/issues/1/urgent"},
		{http.MethodPost, "/api/v1/loops/demo/issues/1/comments"},
		{http.MethodPost, "/api/v1/loops/demo/issues/1/abandon"},
		// The acpx-config can carry an env: map, so reading it is gated on the
		// write scope: anyone who may read it can already rewrite it, and a
		// read-only token gets the rest of the repo config without it (#1373).
		{http.MethodGet, "/api/v1/repos/demo/acpx-config"},
		{http.MethodPatch, "/api/v1/repos/demo/acpx-config"},
	}
	for _, e := range endpoints {
		t.Run(e.method+" "+e.path, func(t *testing.T) {
			req := httptest.NewRequest(e.method, e.path, nil)
			w := httptest.NewRecorder()
			s.ServeHTTP(w, req)
			if w.Code != http.StatusUnauthorized {
				t.Errorf("status %d, want 401 — body=%s", w.Code, w.Body.String())
			}
			var e apiv1.Error
			decode(t, w, &e)
			if e.Error == "" {
				t.Errorf("Error field empty, want a message")
			}
		})
	}
}

// TestAPIv1BearerTokenIsAccepted mirrors TestAPIv1ListLoops but proves the
// cookieAuth / bearerAuth interchangeability declared in the spec — a CLI
// client sending Authorization: Bearer <token> works without a cookie jar.
func TestAPIv1BearerTokenIsAccepted(t *testing.T) {
	s, _ := newTestServer(t)
	_, plain, err := s.cfg.Store.NewToken("alice", "ci",
		[]string{store.TokenScopeRead}, time.Time{}, s.now())
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/loops", nil)
	req.Header.Set("Authorization", "Bearer "+plain)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
}

// TestAPIv1BearerTokenInvalid covers the revoked / expired / unknown cases —
// all three look identical from the client's perspective: a JSON 401.
func TestAPIv1BearerTokenInvalid(t *testing.T) {
	s, _ := newTestServer(t)
	tok, plain, err := s.cfg.Store.NewToken("alice", "ci",
		[]string{store.TokenScopeRead}, time.Time{}, s.now())
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, bearer string
	}{
		{"unknown", "agl_neverexisted"},
		{"empty", ""},
		{"garbage", "not-a-token"},
	}
	// Revoke the live token; its plaintext should now also fail.
	if err := s.cfg.Store.DeleteToken(tok.ID); err != nil {
		t.Fatal(err)
	}
	cases = append(cases, struct{ name, bearer string }{"revoked", plain})
	// Expired token.
	_, expiredPlain, err := s.cfg.Store.NewToken("alice", "short",
		[]string{store.TokenScopeRead}, s.now().Add(time.Minute), s.now())
	if err != nil {
		t.Fatal(err)
	}
	prev := s.now
	s.SetClock(func() time.Time { return prev().Add(2 * time.Minute) })
	defer s.SetClock(prev)
	cases = append(cases, struct{ name, bearer string }{"expired", expiredPlain})

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/v1/loops", nil)
			if c.bearer != "" {
				req.Header.Set("Authorization", "Bearer "+c.bearer)
			}
			w := httptest.NewRecorder()
			s.ServeHTTP(w, req)
			if w.Code != http.StatusUnauthorized {
				t.Fatalf("status %d, want 401 — body=%s", w.Code, w.Body.String())
			}
		})
	}
}

// TestAPIv1ReadTokenForbiddenOnActionEndpoint nails down the scope rule: a
// read-only token can call any GET but must be rejected with 403 on the
// mutating endpoints — anything POST/DELETE under /api/v1.
func TestAPIv1ReadTokenForbiddenOnActionEndpoint(t *testing.T) {
	s, _ := newTestServer(t)
	_, plain, err := s.cfg.Store.NewToken("alice", "ro",
		[]string{store.TokenScopeRead}, time.Time{}, s.now())
	if err != nil {
		t.Fatal(err)
	}
	id, _ := store.NewUserHandle()
	if err := s.cfg.Store.SavePending(&store.Pending{
		User:      store.User{ID: id, Name: "bob", DisplayName: "Bob", CreatedAt: s.now()},
		CreatedAt: s.now(),
	}); err != nil {
		t.Fatal(err)
	}

	actEndpoints := []struct {
		method, path string
	}{
		{http.MethodPost, "/api/v1/passkeys/pending/bob/approve"},
		{http.MethodPost, "/api/v1/passkeys/pending/bob/reject"},
		{http.MethodGet, "/api/v1/tokens"},
		{http.MethodPost, "/api/v1/tokens"},
		{http.MethodDelete, "/api/v1/tokens/abc"},
		{http.MethodPut, "/api/v1/me/forge"},
		{http.MethodDelete, "/api/v1/me/forge"},
		{http.MethodPost, "/api/v1/loops/demo/issues/1/transition"},
		{http.MethodPost, "/api/v1/loops/demo/issues/1/urgent"},
		{http.MethodDelete, "/api/v1/loops/demo/issues/1/urgent"},
		{http.MethodPost, "/api/v1/loops/demo/issues/1/comments"},
		{http.MethodPost, "/api/v1/loops/demo/issues/1/abandon"},
	}
	for _, e := range actEndpoints {
		t.Run(e.method+" "+e.path, func(t *testing.T) {
			req := httptest.NewRequest(e.method, e.path, nil)
			req.Header.Set("Authorization", "Bearer "+plain)
			w := httptest.NewRecorder()
			s.ServeHTTP(w, req)
			if w.Code != http.StatusForbidden {
				t.Errorf("status %d, want 403 — body=%s", w.Code, w.Body.String())
			}
		})
	}
}

// TestAPIv1ActTokenCanCallActionEndpoint is the positive counterpart: a token
// that explicitly carries `act` can drive the mutating endpoints.
func TestAPIv1ActTokenCanCallActionEndpoint(t *testing.T) {
	s, _ := newTestServer(t)
	_, plain, err := s.cfg.Store.NewToken("alice", "rw",
		[]string{store.TokenScopeAct}, time.Time{}, s.now())
	if err != nil {
		t.Fatal(err)
	}
	id, _ := store.NewUserHandle()
	if err := s.cfg.Store.SavePending(&store.Pending{
		User:      store.User{ID: id, Name: "bob", DisplayName: "Bob", CreatedAt: s.now()},
		CreatedAt: s.now(),
	}); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/passkeys/pending/bob/approve", nil)
	req.Header.Set("Authorization", "Bearer "+plain)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
}

func TestAPIv1GetGlobalLock(t *testing.T) {
	s, _ := newTestServer(t)
	w := authedAPI(t, s, http.MethodGet, "/api/v1/lock", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d", w.Code)
	}
	var gl apiv1.GlobalLockView
	decode(t, w, &gl)
	// No lock file written → Held should be false. The other fields are zero.
	if gl.Held {
		t.Errorf("Held=true, want false")
	}
}

// TestAPIv1ListLoopIssuesNotFound asserts a 404 with a JSON error body when
// the loop name is unknown. The same shape powers the other not-found paths.
func TestAPIv1ListLoopIssuesNotFound(t *testing.T) {
	s, _ := newTestServer(t)
	w := authedAPI(t, s, http.MethodGet, "/api/v1/loops/ghost/issues", "")
	if w.Code != http.StatusNotFound {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	var e apiv1.Error
	decode(t, w, &e)
	if !strings.Contains(e.Error, "ghost") {
		t.Errorf("error=%q, want it to name the loop", e.Error)
	}
}

func TestAPIv1ListLoopIssues(t *testing.T) {
	s, _ := newTestServer(t)
	// Seed one issue under the loop.
	dataDir := s.cfg.Data.DataDir
	writeAPITestIssue(t, dataDir, "demo", 7, "plan", time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC))

	w := authedAPI(t, s, http.MethodGet, "/api/v1/loops/demo/issues", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	var page apiv1.IssuesPage
	decode(t, w, &page)
	if page.TotalIssues != 1 {
		t.Errorf("TotalIssues=%d, want 1", page.TotalIssues)
	}
	if len(page.Issues) != 1 || page.Issues[0].Number != 7 {
		t.Fatalf("issues=%+v", page.Issues)
	}
	if page.Issues[0].Prompt != "plan" {
		t.Errorf("Prompt=%q, want plan", page.Issues[0].Prompt)
	}
	if page.Issues[0].IssueURL != "https://example.com/x/y/issues/7" {
		t.Errorf("IssueURL=%q", page.Issues[0].IssueURL)
	}
	// The latency instrumentation (issue #967) rides in a Server-Timing header
	// so the browser attributes the loop page's slowness without daemon access.
	// Assert it is present and parseable — the exact durations are timing- and
	// machine-dependent, so we only pin the metric names.
	st := w.Header().Get("Server-Timing")
	if st == "" {
		t.Fatal("Server-Timing header missing")
	}
	for _, want := range []string{"total", "issues_read", "filter", "enrich", "marshal"} {
		if !strings.Contains(st, want+";dur=") {
			t.Errorf("Server-Timing %q missing metric %q", st, want)
		}
	}
}

// TestToAPIIssueViewOpenQuestions asserts the stage-aware OpenQuestions flag
// (issue #1001) is carried across the apiv1 boundary so the SPA can gate its
// "Answer questions" card on it.
func TestToAPIIssueViewOpenQuestions(t *testing.T) {
	if got := toAPIIssueView(IssueView{OpenQuestions: true}, "", nil); !got.OpenQuestions {
		t.Error("OpenQuestions=true did not survive the mapper")
	}
	if got := toAPIIssueView(IssueView{OpenQuestions: false}, "", nil); got.OpenQuestions {
		t.Error("OpenQuestions=false must stay false through the mapper")
	}
}

// TestToAPIIssueViewPlanDefect asserts the plan-defect reason (issue #1413) is
// carried across the apiv1 boundary verbatim — the SPA shows it as the "Plan
// malformed" chip's tooltip, so the detector's wording is what the human reads.
func TestToAPIIssueViewPlanDefect(t *testing.T) {
	const why = "the final message leaked raw tool-call markup (`</tool_call>`)"
	if got := toAPIIssueView(IssueView{PlanDefect: why}, "", nil); got.PlanDefect != why {
		t.Errorf("PlanDefect = %q, want %q", got.PlanDefect, why)
	}
	if got := toAPIIssueView(IssueView{}, "", nil); got.PlanDefect != "" {
		t.Errorf("a healthy plan must map to an empty PlanDefect, got %q", got.PlanDefect)
	}
}

// TestToAPIIssueViewHasPlanDiff asserts the HasPlanDiff flag (issue #1042) is
// carried across the apiv1 boundary so the SPA can hide the "Plan diff" link
// when there is no earlier revision to diff against.
func TestToAPIIssueViewHasPlanDiff(t *testing.T) {
	if got := toAPIIssueView(IssueView{HasPlanDiff: true}, "", nil); !got.HasPlanDiff {
		t.Error("HasPlanDiff=true did not survive the mapper")
	}
	if got := toAPIIssueView(IssueView{HasPlanDiff: false}, "", nil); got.HasPlanDiff {
		t.Error("HasPlanDiff=false must stay false through the mapper")
	}
}

// TestAPIv1ListLoopIssuesNewestFirst seeds three issues with distinct latest-
// run times and asserts that the response orders them newest-first. The loop
// view leans on this to keep recent activity at the top.
func TestAPIv1ListLoopIssuesNewestFirst(t *testing.T) {
	s, _ := newTestServer(t)
	dataDir := s.cfg.Data.DataDir
	base := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	writeAPITestIssue(t, dataDir, "demo", 1, "plan", base)
	writeAPITestIssue(t, dataDir, "demo", 2, "plan", base.Add(2*time.Hour))
	writeAPITestIssue(t, dataDir, "demo", 3, "plan", base.Add(time.Hour))

	w := authedAPI(t, s, http.MethodGet, "/api/v1/loops/demo/issues", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	var page apiv1.IssuesPage
	decode(t, w, &page)
	if page.TotalIssues != 3 {
		t.Errorf("TotalIssues=%d, want 3", page.TotalIssues)
	}
	got := []int32{page.Issues[0].Number, page.Issues[1].Number, page.Issues[2].Number}
	want := []int32{2, 3, 1}
	if got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Errorf("order=%v, want %v (newest activity first)", got, want)
	}
}

// TestAPIv1ListLoopIssuesTitleFromMirror asserts that the title threaded
// through from the forge mirror reaches the JSON response, so each row in the
// loop view can show something readable.
func TestAPIv1ListLoopIssuesTitleFromMirror(t *testing.T) {
	s, _ := newTestServer(t)
	dataDir := s.cfg.Data.DataDir
	writeAPITestIssue(t, dataDir, "demo", 7, "plan", time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC))
	s.cfg.Data.IssueMirror = func(string, int, bool) IssueMirrorRow {
		return IssueMirrorRow{Labels: []string{"loop/plan"}, Body: "## Plan\n", Title: "Fix the loop view sort order", State: "open", OK: true}
	}

	w := authedAPI(t, s, http.MethodGet, "/api/v1/loops/demo/issues", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	var page apiv1.IssuesPage
	decode(t, w, &page)
	if len(page.Issues) != 1 {
		t.Fatalf("issues=%+v", page.Issues)
	}
	if page.Issues[0].Title != "Fix the loop view sort order" {
		t.Errorf("Title=%q, want the mirrored title", page.Issues[0].Title)
	}
}

// TestAPIv1ListLoopIssuesFilter walks the new ?q / ?wait / ?hasPR / ?label /
// ?ageMaxSeconds query params end-to-end (issue #541). Each case picks one
// predicate so a regression in the parsing or apply-before-pagination order
// surfaces against the smallest possible fixture.
func TestAPIv1ListLoopIssuesFilter(t *testing.T) {
	s, _ := newTestServer(t)
	dataDir := s.cfg.Data.DataDir
	now := s.now()
	// Three issues that differ on every filter dimension: 1 = fresh + has
	// PR, 2 = old + no PR, 3 = brand new + no run.
	writeAPITestIssue(t, dataDir, "demo", 1, "plan", now.Add(-30*time.Minute))
	writeAPITestIssue(t, dataDir, "demo", 2, "plan", now.Add(-72*time.Hour))
	// Issue 3: a "no run yet" entry — bare meta dir without a run dir.
	metaDir := filepath.Join(dataDir, "demo", "issues", "3"+MetaSuffix)
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := meta.New(metaDir).Set("prompt", "plan"); err != nil {
		t.Fatal(err)
	}
	// Stage a plan PR on issue 1 only.
	if err := meta.New(filepath.Join(dataDir, "demo", "issues", "1"+MetaSuffix)).
		Set("plan-pr-number", "17"); err != nil {
		t.Fatal(err)
	}
	// Mirror labels onto issue 2 only, so the label-filter case is unambiguous.
	// The loop/plan-done label keeps issue 2 on the WaitStateHuman side of
	// the no-label branch added in issue #949 — without it the fixture would
	// silently reclassify as WaitStateNoLabel and the wait=human case would
	// stop exercising the human bucket.
	s.cfg.Data.IssueMirror = func(loop string, n int, _ bool) IssueMirrorRow {
		if loop == "demo" && n == 2 {
			return IssueMirrorRow{Labels: []string{"area/infra", "Urgent", "loop/plan-done"}, Title: "Fix flaky upload", State: "open", OK: true}
		}
		return IssueMirrorRow{}
	}

	cases := []struct {
		name        string
		query       string
		wantNumbers []int32
	}{
		{"no filter returns every issue", "", []int32{1, 2, 3}},
		{"q narrows by title via the mirror", "q=flaky", []int32{2}},
		{"q narrows by issue number", "q=1", []int32{1}},
		{"hasPR=true keeps only the issue with a plan PR", "hasPR=true", []int32{1}},
		{"hasPR=false drops the issue with a plan PR", "hasPR=false", []int32{2, 3}},
		{"ageMaxSeconds keeps only the freshly-run issue", "ageMaxSeconds=3600", []int32{1}},
		{"ageMinSeconds keeps the older-than-1d issue", "ageMinSeconds=86400", []int32{2}},
		{"label requires every named label to be on the issue", "label=area/infra&label=Urgent", []int32{2}},
		{"label drops issues that do not have it", "label=blocked", nil},
		{"wait=agent matches the no-run issue", "wait=agent", []int32{3}},
		{"wait=human matches the recently-successful run", "wait=human", []int32{1, 2}},
		{"wait honours an OR of buckets", "wait=human&wait=agent", []int32{1, 2, 3}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			target := "/api/v1/loops/demo/issues"
			if c.query != "" {
				target += "?" + c.query
			}
			w := authedAPI(t, s, http.MethodGet, target, "")
			if w.Code != http.StatusOK {
				t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
			}
			var page apiv1.IssuesPage
			decode(t, w, &page)
			if int(page.TotalIssues) != len(c.wantNumbers) {
				t.Errorf("TotalIssues=%d, want %d", page.TotalIssues, len(c.wantNumbers))
			}
			got := make([]int32, 0, len(page.Issues))
			for _, iv := range page.Issues {
				got = append(got, iv.Number)
			}
			if !equalInt32Slices(got, c.wantNumbers) {
				t.Errorf("issues=%v, want %v", got, c.wantNumbers)
			}
		})
	}
}

// TestAPIv1ListLoopIssuesFilterRejectsBadWait pins the 400 behaviour for an
// unrecognised ?wait= value, so an SPA bug surfaces loudly instead of the
// server silently returning every issue.
func TestAPIv1ListLoopIssuesFilterRejectsBadWait(t *testing.T) {
	s, _ := newTestServer(t)
	w := authedAPI(t, s, http.MethodGet, "/api/v1/loops/demo/issues?wait=nonsense", "")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400 — body=%s", w.Code, w.Body.String())
	}
}

// TestAPIv1ListLoopIssuesExcludesClosed pins issue #895: the default list
// omits closed issues, and passing ?wait=closed brings them back. Without
// this, a closed issue with a recent run (like #254 in sharedinbox) would
// sit at the top of the loop view and mislabel itself as "waiting for human".
func TestAPIv1ListLoopIssuesExcludesClosed(t *testing.T) {
	s, _ := newTestServer(t)
	dataDir := s.cfg.Data.DataDir
	base := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	// Issue 1 is open, issue 2 is closed. Issue 2 has the newer run so it
	// would otherwise sort to the top of the default list.
	writeAPITestIssue(t, dataDir, "demo", 1, "plan", base)
	writeAPITestIssue(t, dataDir, "demo", 2, "plan", base.Add(time.Hour))
	s.cfg.Data.IssueMirror = func(loop string, n int, _ bool) IssueMirrorRow {
		state := "open"
		if n == 2 {
			state = "closed"
		}
		return IssueMirrorRow{State: state, OK: true}
	}

	// Default: closed issue is excluded even though it is the newest.
	w := authedAPI(t, s, http.MethodGet, "/api/v1/loops/demo/issues", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	var page apiv1.IssuesPage
	decode(t, w, &page)
	if page.TotalIssues != 1 || len(page.Issues) != 1 || page.Issues[0].Number != 1 {
		t.Errorf("default page=%+v, want just issue 1", page.Issues)
	}

	// Opt-in via wait=closed: returns only the closed issue.
	w = authedAPI(t, s, http.MethodGet, "/api/v1/loops/demo/issues?wait=closed", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	decode(t, w, &page)
	if page.TotalIssues != 1 || len(page.Issues) != 1 || page.Issues[0].Number != 2 {
		t.Errorf("wait=closed page=%+v, want just issue 2", page.Issues)
	}

	// Union: wait=human&wait=closed returns both.
	w = authedAPI(t, s, http.MethodGet, "/api/v1/loops/demo/issues?wait=human&wait=closed", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	decode(t, w, &page)
	if page.TotalIssues != 2 {
		t.Errorf("wait=human&wait=closed TotalIssues=%d, want 2", page.TotalIssues)
	}
}

// TestAPIv1ListLoopIssuesFilterPaginatesAfterFilter pins the ordering of
// filter-then-paginate: when both are set the page indices apply to the
// filtered result, not the unbounded loop, so totalIssues reports the
// matching count and the SPA's "load more" maths stays correct.
func TestAPIv1ListLoopIssuesFilterPaginatesAfterFilter(t *testing.T) {
	s, _ := newTestServer(t)
	dataDir := s.cfg.Data.DataDir
	base := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	// Five issues; only the three with even numbers carry the staged PR.
	for i := 1; i <= 5; i++ {
		writeAPITestIssue(t, dataDir, "demo", i, "plan", base.Add(time.Duration(i)*time.Hour))
		if i%2 == 0 {
			if err := meta.New(filepath.Join(dataDir, "demo", "issues", strconv.Itoa(i)+MetaSuffix)).
				Set("plan-pr-number", "9"); err != nil {
				t.Fatal(err)
			}
		}
	}
	w := authedAPI(t, s, http.MethodGet,
		"/api/v1/loops/demo/issues?hasPR=true&offset=1&limit=1", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	var page apiv1.IssuesPage
	decode(t, w, &page)
	// Issues 4 and 2 match (newest-first); offset=1 picks issue 2.
	if page.TotalIssues != 2 {
		t.Errorf("TotalIssues=%d, want 2 (matching, not unbounded)", page.TotalIssues)
	}
	if len(page.Issues) != 1 || page.Issues[0].Number != 2 {
		t.Errorf("page=%+v, want [issue 2]", page.Issues)
	}
}

// TestAPIv1ListLoopIssuesWaitStateField asserts the new computed waitState is
// present on every IssueView in the response — the SPA renders the row chip
// off it.
func TestAPIv1ListLoopIssuesWaitStateField(t *testing.T) {
	s, _ := newTestServer(t)
	dataDir := s.cfg.Data.DataDir
	writeAPITestIssue(t, dataDir, "demo", 7, "plan", time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC))
	w := authedAPI(t, s, http.MethodGet, "/api/v1/loops/demo/issues", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	var page apiv1.IssuesPage
	decode(t, w, &page)
	if len(page.Issues) != 1 {
		t.Fatalf("issues=%+v", page.Issues)
	}
	if page.Issues[0].WaitState == "" {
		t.Errorf("WaitState empty, want a populated bucket")
	}
}

func equalInt32Slices(a, b []int32) bool {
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

// TestAPIv1ListLoopIssuesPagination asserts the offset/limit window over a
// seeded set, including the unbounded TotalIssues so the SPA can decide
// whether to offer "load more".
func TestAPIv1ListLoopIssuesPagination(t *testing.T) {
	s, _ := newTestServer(t)
	dataDir := s.cfg.Data.DataDir
	base := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	// Seed five issues with strictly-decreasing latest-run times so the loop-
	// view ordering is the input order 5,4,3,2,1.
	for i := 1; i <= 5; i++ {
		writeAPITestIssue(t, dataDir, "demo", i, "plan", base.Add(time.Duration(i)*time.Hour))
	}

	w := authedAPI(t, s, http.MethodGet, "/api/v1/loops/demo/issues?offset=2&limit=2", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	var page apiv1.IssuesPage
	decode(t, w, &page)
	if page.TotalIssues != 5 {
		t.Errorf("TotalIssues=%d, want 5", page.TotalIssues)
	}
	if len(page.Issues) != 2 || page.Issues[0].Number != 3 || page.Issues[1].Number != 2 {
		t.Errorf("page=%+v, want issues [3,2]", page.Issues)
	}
}

func TestAPIv1GetIssue(t *testing.T) {
	s, _ := newTestServer(t)
	dataDir := s.cfg.Data.DataDir
	runStart := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	writeAPITestIssue(t, dataDir, "demo", 7, "plan", runStart)

	w := authedAPI(t, s, http.MethodGet, "/api/v1/loops/demo/issues/7", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	var detail apiv1.IssueDetail
	decode(t, w, &detail)
	if detail.Issue.Number != 7 {
		t.Errorf("Number=%d, want 7", detail.Issue.Number)
	}
	if detail.TotalRuns != 1 {
		t.Errorf("TotalRuns=%d, want 1", detail.TotalRuns)
	}
	if len(detail.Runs) != 1 {
		t.Fatalf("Runs=%v", detail.Runs)
	}
	if !detail.Runs[0].Expanded {
		t.Errorf("first run on the first page must have Expanded=true")
	}
	if detail.Runs[0].LoopName != "demo" || detail.Runs[0].IssueNum != 7 {
		t.Errorf("Run LoopName/IssueNum mismatch: %+v", detail.Runs[0])
	}
}

// TestAPIv1GetPlanDiff covers the three shapes GetPlanDiff must return
// (issue #593): 404 when the issue body carries no plan block yet (nothing
// to diff); 200 with an empty prev when the plan exists but no earlier
// revision was recorded (first-ever plan); 200 with both fields populated
// after a prior revision was snapshotted via planPrevBodyKey.
func TestAPIv1GetPlanDiff(t *testing.T) {
	s, _ := newTestServer(t)
	dataDir := s.cfg.Data.DataDir
	runStart := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	writeAPITestIssue(t, dataDir, "demo", 7, "plan", runStart)

	// Case 1: no plan block in the mirrored body → 404.
	s.cfg.Data.IssueMirror = func(loopName string, n int, _ bool) IssueMirrorRow {
		if loopName == "demo" && n == 7 {
			return IssueMirrorRow{Body: "no plan here", State: "open", OK: true}
		}
		return IssueMirrorRow{}
	}
	w := authedAPI(t, s, http.MethodGet, "/api/v1/loops/demo/issues/7/plan-diff", "")
	if w.Code != http.StatusNotFound {
		t.Fatalf("no-plan case: status %d, want 404 — body=%s", w.Code, w.Body.String())
	}

	// Case 2: plan block present, no prev recorded → 200 with prev="".
	planBody := "<!-- agentloop:plan -->\ncurrent plan text\n<!-- /agentloop:plan -->"
	s.cfg.Data.IssueMirror = func(loopName string, n int, _ bool) IssueMirrorRow {
		if loopName == "demo" && n == 7 {
			return IssueMirrorRow{Body: planBody, State: "open", OK: true}
		}
		return IssueMirrorRow{}
	}
	w = authedAPI(t, s, http.MethodGet, "/api/v1/loops/demo/issues/7/plan-diff", "")
	if w.Code != http.StatusOK {
		t.Fatalf("first-plan case: status %d, want 200 — body=%s", w.Code, w.Body.String())
	}
	var diff apiv1.PlanDiff
	decode(t, w, &diff)
	if diff.Prev != "" {
		t.Errorf("first-plan case: Prev=%q, want empty", diff.Prev)
	}
	if diff.Current != "current plan text" {
		t.Errorf("first-plan case: Current=%q, want %q", diff.Current, "current plan text")
	}

	// Case 3: prev snapshot present → 200 with both fields.
	metaDir := filepath.Join(dataDir, "demo", "issues", "7"+MetaSuffix)
	if err := meta.New(metaDir).Set(loop.PlanPrevBodyKey, "previous plan text"); err != nil {
		t.Fatal(err)
	}
	w = authedAPI(t, s, http.MethodGet, "/api/v1/loops/demo/issues/7/plan-diff", "")
	if w.Code != http.StatusOK {
		t.Fatalf("prev+current case: status %d, want 200 — body=%s", w.Code, w.Body.String())
	}
	decode(t, w, &diff)
	if diff.Prev != "previous plan text" {
		t.Errorf("prev+current case: Prev=%q, want %q", diff.Prev, "previous plan text")
	}
	if diff.Current != "current plan text" {
		t.Errorf("prev+current case: Current=%q, want %q", diff.Current, "current plan text")
	}
}

func TestAPIv1ListIssueRunsPagination(t *testing.T) {
	s, _ := newTestServer(t)
	dataDir := s.cfg.Data.DataDir
	base := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	writeAPITestIssue(t, dataDir, "demo", 7, "plan", base)
	// Append two more runs so the issue has three in total. Stage an
	// acpx-config on the newest one so the test also asserts the account
	// label round-trips through the API (issue #543).
	metaDir := filepath.Join(dataDir, "demo", "issues", "7"+MetaSuffix)
	st := meta.New(metaDir)
	for _, off := range []time.Duration{time.Hour, 2 * time.Hour} {
		runDir, err := st.CreateRun(base.Add(off))
		if err != nil {
			t.Fatal(err)
		}
		if off == 2*time.Hour {
			if _, err := agent.WriteConfig(runDir, &agent.Config{Agent: "claude", Account: "personal"}); err != nil {
				t.Fatal(err)
			}
		}
	}
	w := authedAPI(t, s, http.MethodGet, "/api/v1/loops/demo/issues/7/runs?offset=0&limit=1", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	var page apiv1.RunsPage
	decode(t, w, &page)
	if page.TotalRuns != 3 {
		t.Errorf("TotalRuns=%d, want 3", page.TotalRuns)
	}
	if len(page.Runs) != 1 {
		t.Fatalf("Runs len=%d, want 1", len(page.Runs))
	}
	if got := page.Runs[0].Account; got != "personal" {
		t.Errorf("Runs[0].Account = %q, want %q", got, "personal")
	}
}

func TestAPIv1GetRun(t *testing.T) {
	s, _ := newTestServer(t)
	dataDir := s.cfg.Data.DataDir
	runStart := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	writeAPITestIssue(t, dataDir, "demo", 7, "plan", runStart)

	// Locate the run directory name.
	metaDir := filepath.Join(dataDir, "demo", "issues", "7"+MetaSuffix)
	starts, err := meta.New(metaDir).RunStarts()
	if err != nil || len(starts) != 1 {
		t.Fatalf("RunStarts: starts=%v err=%v", starts, err)
	}
	runName := runDirName(starts[0])

	w := authedAPI(t, s, http.MethodGet, "/api/v1/loops/demo/issues/7/runs/"+runName, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	var rd apiv1.RunDetail
	decode(t, w, &rd)
	if rd.LoopName != "demo" || rd.IssueNum != 7 || rd.Name != runName {
		t.Errorf("RunDetail mismatch: %+v", rd)
	}
	if !rd.HasOutput {
		t.Errorf("HasOutput=false, want true (writeAPITestIssue writes output.json)")
	}
}

// TestToAPIRunDetailModelFields asserts the effective model, tool, vendor,
// requested model and account cross the API boundary into the DTO (issue #987).
func TestToAPIRunDetailModelFields(t *testing.T) {
	d := &RunDetail{
		LoopName:       "demo",
		IssueNum:       7,
		Name:           "run-x",
		Agent:          "claude",
		Vendor:         "Anthropic",
		RequestedModel: "claude-sonnet-4-5",
		Account:        "work@acme",
		Result:         &agent.Result{Model: "claude-opus-4-8"},
	}
	got := toAPIRunDetail(d)
	if got.Agent != "claude" || got.Vendor != "Anthropic" ||
		got.RequestedModel != "claude-sonnet-4-5" || got.Account != "work@acme" {
		t.Errorf("config-derived fields = %q/%q/%q/%q, want claude/Anthropic/claude-sonnet-4-5/work@acme",
			got.Agent, got.Vendor, got.RequestedModel, got.Account)
	}
	if got.Result == nil || got.Result.Model != "claude-opus-4-8" {
		t.Errorf("Result.Model = %+v, want claude-opus-4-8", got.Result)
	}
}

func TestToAPIRunDetailDiagnosticsFields(t *testing.T) {
	d := &RunDetail{
		LoopName:           "demo",
		IssueNum:           7,
		Name:               "run-x",
		HasStderr:          true,
		StderrTail:         "stderr tail line",
		StderrTruncated:    true,
		HasPodLog:          true,
		PodLogTail:         "worker pod log tail",
		PodLogTruncated:    true,
		HasPodEvents:       true,
		PodEventsTail:      "pod event line",
		PodEventsTruncated: false,
	}
	got := toAPIRunDetail(d)
	if !got.HasStderr || got.StderrTail != "stderr tail line" || !got.StderrTruncated {
		t.Errorf("Stderr fields = %v/%q/%v, want true/'stderr tail line'/true",
			got.HasStderr, got.StderrTail, got.StderrTruncated)
	}
	if !got.HasPodLog || got.PodLogTail != "worker pod log tail" || !got.PodLogTruncated {
		t.Errorf("PodLog fields = %v/%q/%v, want true/'worker pod log tail'/true",
			got.HasPodLog, got.PodLogTail, got.PodLogTruncated)
	}
	if !got.HasPodEvents || got.PodEventsTail != "pod event line" || got.PodEventsTruncated {
		t.Errorf("PodEvents fields = %v/%q/%v, want true/'pod event line'/false",
			got.HasPodEvents, got.PodEventsTail, got.PodEventsTruncated)
	}
}

func TestAPIv1GetRunNotFound(t *testing.T) {
	s, _ := newTestServer(t)
	dataDir := s.cfg.Data.DataDir
	writeAPITestIssue(t, dataDir, "demo", 7, "plan", time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC))
	// Spec-conformant run name that does not exist on disk.
	w := authedAPI(t, s, http.MethodGet,
		"/api/v1/loops/demo/issues/7/runs/run-20300101T000000.000000000Z", "")
	if w.Code != http.StatusNotFound {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
}

func TestAPIv1GetRunFile(t *testing.T) {
	s, _ := newTestServer(t)
	dataDir := s.cfg.Data.DataDir
	runStart := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	writeAPITestIssue(t, dataDir, "demo", 7, "plan", runStart)

	metaDir := filepath.Join(dataDir, "demo", "issues", "7"+MetaSuffix)
	starts, _ := meta.New(metaDir).RunStarts()
	runName := runDirName(starts[0])
	runDir := filepath.Join(metaDir, runName)

	// Seed prompt.md and stderr so we can exercise their MIME types too.
	if err := os.WriteFile(filepath.Join(runDir, agent.PromptFile), []byte("# hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDir, agent.StderrFile), []byte("boom\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// prompt.md (#993) and stderr (#1005) are rendered to styled HTML pages, so
	// they are served as text/html with the content wrapped in elements rather
	// than dumped raw; the other files keep their raw MIME type and inline
	// Content-Disposition.
	cases := []struct {
		file       string
		wantCT     string
		wantBod    string
		wantInline bool
	}{
		{"output.json", "application/json; charset=utf-8", `"stopReason"`, true},
		{"prompt.md", "text/html; charset=utf-8", "<h1", false},
		{"stderr", "text/html; charset=utf-8", "<pre class=\"log\">boom", false},
	}
	for _, tc := range cases {
		t.Run(tc.file, func(t *testing.T) {
			w := authedAPI(t, s, http.MethodGet,
				"/api/v1/loops/demo/issues/7/runs/"+runName+"/files/"+tc.file, "")
			if w.Code != http.StatusOK {
				t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
			}
			if ct := w.Header().Get("Content-Type"); ct != tc.wantCT {
				t.Errorf("Content-Type=%q, want %q", ct, tc.wantCT)
			}
			cd := w.Header().Get("Content-Disposition")
			if tc.wantInline && !strings.HasPrefix(cd, "inline;") {
				t.Errorf("Content-Disposition=%q, want inline", cd)
			}
			if xcto := w.Header().Get("X-Content-Type-Options"); xcto != "nosniff" {
				t.Errorf("X-Content-Type-Options=%q, want nosniff", xcto)
			}
			if !strings.Contains(w.Body.String(), tc.wantBod) {
				t.Errorf("body did not include %q; got %q", tc.wantBod, w.Body.String())
			}
		})
	}

	// The on-disk files are prompt.md and stderr; the spec enum reflects
	// that, so a request for the pre-fix names must not silently succeed.
	for _, legacy := range []string{"prompt.txt", "stderr.log"} {
		t.Run("legacy_"+legacy, func(t *testing.T) {
			w := authedAPI(t, s, http.MethodGet,
				"/api/v1/loops/demo/issues/7/runs/"+runName+"/files/"+legacy, "")
			if w.Code == http.StatusOK {
				t.Errorf("legacy name %q returned 200, want 4xx", legacy)
			}
		})
	}
}

func TestAPIv1GetDashboard(t *testing.T) {
	s, _ := newTestServer(t)
	dataDir := s.cfg.Data.DataDir
	// Seed two issues on different clocks so the recent-issues strip has
	// an ordering to assert (freshest first, cross-loop).
	writeAPITestIssue(t, dataDir, "demo", 7, "plan", time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC))
	writeAPITestIssue(t, dataDir, "demo", 8, "plan", time.Date(2026, 5, 2, 12, 0, 0, 0, time.UTC))

	w := authedAPI(t, s, http.MethodGet, "/api/v1/dashboard", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	var dv apiv1.DashboardView
	decode(t, w, &dv)
	if _, ok := dv.PerLoop["demo"]; !ok {
		t.Fatalf("PerLoop missing demo: %+v", dv)
	}
	// Two issues with a successful plan run → Done=2; no CI gate on plan.
	if dv.PerLoop["demo"].Total != 2 || dv.PerLoop["demo"].Done != 2 {
		t.Errorf("PerLoop[demo]=%+v, want Total=2 Done=2", dv.PerLoop["demo"])
	}
	if dv.Total.Total != 2 {
		t.Errorf("Total.Total=%d, want 2", dv.Total.Total)
	}
	if string(dv.Total.Health) == "" || string(dv.Total.Badge.Kind) == "" {
		t.Errorf("Health/Badge missing on aggregated total: %+v", dv.Total)
	}
	// Recent-issues strip (issue #755) — freshest first; every row carries
	// the loop name so the SPA can build the deep link.
	if len(dv.RecentIssues) != 2 {
		t.Fatalf("RecentIssues len = %d, want 2 — %+v", len(dv.RecentIssues), dv.RecentIssues)
	}
	if dv.RecentIssues[0].Number != 8 || dv.RecentIssues[0].Loop != "demo" {
		t.Errorf("RecentIssues[0] = %+v, want #8 in loop demo", dv.RecentIssues[0])
	}
	if dv.RecentIssues[1].Number != 7 || dv.RecentIssues[1].Loop != "demo" {
		t.Errorf("RecentIssues[1] = %+v, want #7 in loop demo", dv.RecentIssues[1])
	}
	if dv.RecentIssues[0].WaitState == "" {
		t.Errorf("RecentIssues[0].WaitState is empty, want a bucket")
	}
}

// TestAPIv1GetDashboardServesPollerCache proves the fast-path from issue #908:
// when the Poller has already published a DashboardView snapshot, the HTTP
// handler streams those bytes back verbatim instead of recomputing. The test
// installs a Poller, drives one tick to populate the snapshot, and asserts
// the response body byte-matches what LatestDashboard returns.
func TestAPIv1GetDashboardServesPollerCache(t *testing.T) {
	s, _ := newTestServer(t)
	dataDir := s.cfg.Data.DataDir
	writeAPITestIssue(t, dataDir, "demo", 21, "plan", time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC))

	now := s.now()
	p := &Poller{Data: s.cfg.Data, Broker: s.broker, Now: func() time.Time { return now }}
	p.tick()
	s.pollerMu.Lock()
	s.poller = p
	s.pollerMu.Unlock()
	t.Cleanup(func() {
		s.pollerMu.Lock()
		s.poller = nil
		s.pollerMu.Unlock()
	})

	cached := p.LatestDashboard()
	if len(cached) == 0 {
		t.Fatal("Poller.LatestDashboard returned empty after tick — cache was not populated")
	}

	w := authedAPI(t, s, http.MethodGet, "/api/v1/dashboard", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	if got := w.Body.Bytes(); string(got) != string(cached) {
		t.Errorf("response body mismatch:\n got %s\nwant %s", got, cached)
	}
	// The cached payload must still decode as a real DashboardView so the
	// SPA does not have to branch on shape between cached and live paths.
	var dv apiv1.DashboardView
	decode(t, w, &dv)
	if _, ok := dv.PerLoop["demo"]; !ok {
		t.Errorf("cached body missing PerLoop[demo]: %+v", dv)
	}
}

// TestAPIv1GetDashboardCacheMissComputes proves the fallback path: with no
// Poller wired (a freshly started server), GetDashboard still returns a
// correct, fully-computed DashboardView rather than a stale or empty one.
func TestAPIv1GetDashboardCacheMissComputes(t *testing.T) {
	s, _ := newTestServer(t)
	dataDir := s.cfg.Data.DataDir
	writeAPITestIssue(t, dataDir, "demo", 33, "plan", time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC))

	// No Poller installed → latestDashboardJSON returns nil → live compute.
	if got := s.latestDashboardJSON(); got != nil {
		t.Fatalf("latestDashboardJSON on fresh server = %s, want nil", got)
	}

	w := authedAPI(t, s, http.MethodGet, "/api/v1/dashboard", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	var dv apiv1.DashboardView
	decode(t, w, &dv)
	if _, ok := dv.PerLoop["demo"]; !ok {
		t.Fatalf("PerLoop missing demo on cache-miss path: %+v", dv)
	}
	if dv.PerLoop["demo"].Total != 1 {
		t.Errorf("PerLoop[demo].Total = %d, want 1", dv.PerLoop["demo"].Total)
	}
}

func TestAPIv1ListPasskeys(t *testing.T) {
	s, _ := newTestServer(t)
	// alice — approved user (the signed-in operator), bob — pending registration.
	idA, _ := store.NewUserHandle()
	if err := s.cfg.Store.SaveUser(&store.User{
		ID: idA, Name: "alice", DisplayName: "Alice", CreatedAt: s.now(),
	}); err != nil {
		t.Fatal(err)
	}
	idB, _ := store.NewUserHandle()
	if err := s.cfg.Store.SavePending(&store.Pending{
		User:       store.User{ID: idB, Name: "bob", DisplayName: "Bob", CreatedAt: s.now()},
		CreatedAt:  s.now(),
		RemoteAddr: "10.0.0.5:60000",
	}); err != nil {
		t.Fatal(err)
	}

	wp := authedAPI(t, s, http.MethodGet, "/api/v1/passkeys/pending", "")
	if wp.Code != http.StatusOK {
		t.Fatalf("status %d", wp.Code)
	}
	var pending []apiv1.PendingPasskey
	decode(t, wp, &pending)
	if len(pending) != 1 || pending[0].Username != "bob" || pending[0].RemoteAddr != "10.0.0.5:60000" {
		t.Errorf("pending=%+v", pending)
	}

	wa := authedAPI(t, s, http.MethodGet, "/api/v1/passkeys", "")
	if wa.Code != http.StatusOK {
		t.Fatalf("status %d", wa.Code)
	}
	var approved []apiv1.ApprovedPasskey
	decode(t, wa, &approved)
	if len(approved) != 1 || approved[0].Username != "alice" {
		t.Errorf("approved=%+v", approved)
	}
}

func TestAPIv1ApprovePendingPasskey(t *testing.T) {
	s, _ := newTestServer(t)
	id, _ := store.NewUserHandle()
	if err := s.cfg.Store.SavePending(&store.Pending{
		User:      store.User{ID: id, Name: "bob", DisplayName: "Bob", CreatedAt: s.now()},
		CreatedAt: s.now(),
	}); err != nil {
		t.Fatal(err)
	}

	w := authedAPI(t, s, http.MethodPost, "/api/v1/passkeys/pending/bob/approve", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	var ap apiv1.ApprovedPasskey
	decode(t, w, &ap)
	if ap.Username != "bob" || ap.DisplayName != "Bob" {
		t.Errorf("approved=%+v", ap)
	}
	// Pending must now be gone, approved must exist.
	if _, ok, _ := s.cfg.Store.GetPending("bob"); ok {
		t.Errorf("pending file still present after approve")
	}
	if _, ok, _ := s.cfg.Store.GetUser("bob"); !ok {
		t.Errorf("approved user file missing after approve")
	}
}

func TestAPIv1ApprovePendingPasskeyNotFound(t *testing.T) {
	s, _ := newTestServer(t)
	w := authedAPI(t, s, http.MethodPost, "/api/v1/passkeys/pending/ghost/approve", "")
	if w.Code != http.StatusNotFound {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	var e apiv1.Error
	decode(t, w, &e)
	if !strings.Contains(e.Error, "ghost") {
		t.Errorf("error=%q", e.Error)
	}
}

func TestAPIv1ApprovePendingPasskeyConflict(t *testing.T) {
	s, _ := newTestServer(t)
	// An approved bob already exists.
	idA, _ := store.NewUserHandle()
	if err := s.cfg.Store.SaveUser(&store.User{
		ID: idA, Name: "bob", DisplayName: "Bob", CreatedAt: s.now(),
	}); err != nil {
		t.Fatal(err)
	}
	// Hand-craft a pending file on disk under the same name. SavePending
	// itself refuses (matches the CLI behaviour), so write directly.
	pendingPath := filepath.Join(s.cfg.Store.Dir(), "pending", "bob.json")
	if err := os.MkdirAll(filepath.Dir(pendingPath), 0o755); err != nil {
		t.Fatal(err)
	}
	idB, _ := store.NewUserHandle()
	p := store.Pending{User: store.User{ID: idB, Name: "bob", DisplayName: "Bob v2", CreatedAt: s.now()}, CreatedAt: s.now()}
	b, _ := json.Marshal(p)
	if err := os.WriteFile(pendingPath, b, 0o600); err != nil {
		t.Fatal(err)
	}

	w := authedAPI(t, s, http.MethodPost, "/api/v1/passkeys/pending/bob/approve", "")
	if w.Code != http.StatusConflict {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
}

func TestAPIv1RejectPendingPasskey(t *testing.T) {
	s, _ := newTestServer(t)
	id, _ := store.NewUserHandle()
	if err := s.cfg.Store.SavePending(&store.Pending{
		User:      store.User{ID: id, Name: "bob", DisplayName: "Bob", CreatedAt: s.now()},
		CreatedAt: s.now(),
	}); err != nil {
		t.Fatal(err)
	}

	w := authedAPI(t, s, http.MethodPost, "/api/v1/passkeys/pending/bob/reject", "")
	if w.Code != http.StatusNoContent {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	if _, ok, _ := s.cfg.Store.GetPending("bob"); ok {
		t.Errorf("pending file still present after reject")
	}
}

// TestAPIv1RejectPendingPasskeyForbidsSelf guards the rule that an operator
// cannot delete their own pending second-device registration. Locking
// themselves out would be unrecoverable from the UI.
func TestAPIv1RejectPendingPasskeyForbidsSelf(t *testing.T) {
	s, _ := newTestServer(t)
	id, _ := store.NewUserHandle()
	if err := s.cfg.Store.SavePending(&store.Pending{
		User:      store.User{ID: id, Name: "alice", DisplayName: "Alice", CreatedAt: s.now()},
		CreatedAt: s.now(),
	}); err != nil {
		t.Fatal(err)
	}

	w := authedAPIAs(t, s, "alice", http.MethodPost, "/api/v1/passkeys/pending/alice/reject", "")
	if w.Code != http.StatusForbidden {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	var e apiv1.Error
	decode(t, w, &e)
	if !strings.Contains(e.Error, "your own") {
		t.Errorf("error=%q, want it to mention 'your own'", e.Error)
	}
	// Self-pending file is preserved when reject is refused.
	if _, ok, _ := s.cfg.Store.GetPending("alice"); !ok {
		t.Errorf("self-rejection should not have deleted the pending file")
	}
}

func TestAPIv1RejectPendingPasskeyNotFound(t *testing.T) {
	s, _ := newTestServer(t)
	w := authedAPI(t, s, http.MethodPost, "/api/v1/passkeys/pending/ghost/reject", "")
	if w.Code != http.StatusNotFound {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
}

// TestAPIv1CreateAndListTokens drives the token management endpoints over the
// real HTTP surface — the operator's cookie session creates a token, lists it,
// then revokes it. The plaintext must be present on creation and never echoed
// again.
func TestAPIv1CreateAndListTokens(t *testing.T) {
	s, _ := newTestServer(t)
	body := `{"name":"ci ingest","scopes":["read"]}`
	w := authedAPI(t, s, http.MethodPost, "/api/v1/tokens", body)
	if w.Code != http.StatusCreated {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	var created apiv1.TokenCreated
	decode(t, w, &created)
	if !strings.HasPrefix(created.Plaintext, "agl_") {
		t.Errorf("plaintext=%q, want agl_ prefix", created.Plaintext)
	}
	if created.Token.Id == "" || created.Token.Username != "alice" {
		t.Errorf("Token=%+v", created.Token)
	}

	// List must show the token; the plaintext must not be re-served.
	wl := authedAPI(t, s, http.MethodGet, "/api/v1/tokens", "")
	if wl.Code != http.StatusOK {
		t.Fatalf("list status %d", wl.Code)
	}
	if strings.Contains(wl.Body.String(), created.Plaintext) {
		t.Errorf("ListTokens leaked the plaintext: %s", wl.Body.String())
	}
	var list []apiv1.TokenView
	decode(t, wl, &list)
	if len(list) != 1 || list[0].Id != created.Token.Id {
		t.Fatalf("list=%+v", list)
	}

	// Bearer-authenticated GET works with the freshly minted plaintext.
	greq := httptest.NewRequest(http.MethodGet, "/api/v1/loops", nil)
	greq.Header.Set("Authorization", "Bearer "+created.Plaintext)
	gw := httptest.NewRecorder()
	s.ServeHTTP(gw, greq)
	if gw.Code != http.StatusOK {
		t.Fatalf("bearer-GET status %d, body=%s", gw.Code, gw.Body.String())
	}

	// Revoke; the same plaintext must now 401 on subsequent requests.
	rw := authedAPI(t, s, http.MethodDelete, "/api/v1/tokens/"+created.Token.Id, "")
	if rw.Code != http.StatusNoContent {
		t.Fatalf("revoke status %d, body=%s", rw.Code, rw.Body.String())
	}
	greq = httptest.NewRequest(http.MethodGet, "/api/v1/loops", nil)
	greq.Header.Set("Authorization", "Bearer "+created.Plaintext)
	gw = httptest.NewRecorder()
	s.ServeHTTP(gw, greq)
	if gw.Code != http.StatusUnauthorized {
		t.Errorf("post-revoke status %d, want 401", gw.Code)
	}
}

// TestAPIv1RevokeTokenNotFound is the 404 path on revoke.
func TestAPIv1RevokeTokenNotFound(t *testing.T) {
	s, _ := newTestServer(t)
	w := authedAPI(t, s, http.MethodDelete, "/api/v1/tokens/no-such-token", "")
	if w.Code != http.StatusNotFound {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
}

// TestAPIv1CreateTokenRejectsEmptyName is the 400 path on create.
func TestAPIv1CreateTokenRejectsEmptyName(t *testing.T) {
	s, _ := newTestServer(t)
	w := authedAPI(t, s, http.MethodPost, "/api/v1/tokens", `{"name":""}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
}

// TestAPIv1GetLoopTokenStats asserts the token-overview endpoint returns the
// expected totals, top-issues table and zero-filled per-day timeline. The
// fixture seeds two runs across two days for one issue plus one zero-token
// run that must be excluded (issue #525).
func TestAPIv1GetLoopTokenStats(t *testing.T) {
	s, _ := newTestServer(t)
	dataDir := s.cfg.Data.DataDir
	now := s.now()

	writeAPITestRunStats(t, dataDir, "demo", 11, now.Add(-25*time.Hour), now.Add(-25*time.Hour+time.Minute), 800, 200)
	writeAPITestRunStats(t, dataDir, "demo", 11, now.Add(-1*time.Hour), now.Add(-30*time.Minute), 200, 50)
	// Zero-token row (e.g. infra pod-start failure) — must not appear in the
	// top-issues table.
	writeAPITestRunStats(t, dataDir, "demo", 12, now.Add(-2*time.Hour), now.Add(-time.Hour), 0, 0)

	w := authedAPI(t, s, http.MethodGet, "/api/v1/loops/demo/stats/tokens", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	var got apiv1.TokenStatsView
	decode(t, w, &got)
	if got.DaysWindow != 30 {
		t.Errorf("DaysWindow=%d, want 30 (default)", got.DaysWindow)
	}
	if got.TotalInput != 1000 || got.TotalOutput != 250 {
		t.Errorf("totals = (in=%d, out=%d), want (1000, 250)", got.TotalInput, got.TotalOutput)
	}
	if got.TotalRuns != 2 {
		t.Errorf("TotalRuns=%d, want 2", got.TotalRuns)
	}
	if len(got.TopIssues) != 1 || got.TopIssues[0].Number != 11 {
		t.Fatalf("TopIssues=%+v, want one row for issue 11", got.TopIssues)
	}
	if got.TopIssues[0].RunCount != 2 {
		t.Errorf("TopIssues[0].RunCount=%d, want 2", got.TopIssues[0].RunCount)
	}
	if len(got.Timeline) != 30 {
		t.Fatalf("Timeline len=%d, want 30", len(got.Timeline))
	}
	// Today's bucket holds the -1h run; yesterday's holds the -25h run.
	today := got.Timeline[len(got.Timeline)-1]
	if today.InputTokens != 200 || today.OutputTokens != 50 {
		t.Errorf("today bucket = (in=%d, out=%d), want (200, 50)", today.InputTokens, today.OutputTokens)
	}
}

// TestAPIv1GetLoopTokenStatsNotFound asserts an unknown loop is a 404 so
// hand-crafted URLs surface a structured error.
func TestAPIv1GetLoopTokenStatsNotFound(t *testing.T) {
	s, _ := newTestServer(t)
	w := authedAPI(t, s, http.MethodGet, "/api/v1/loops/nope/stats/tokens", "")
	if w.Code != http.StatusNotFound {
		t.Fatalf("status %d, want 404 — body=%s", w.Code, w.Body.String())
	}
}

// TestAPIv1GetRunCostStats seeds two runs under the test loop and asserts the
// cross-loop run-cost dashboard (issue #633) returns them in the leaderboard,
// grouped correctly by loop/phase and with a populated per-day timeline.
func TestAPIv1GetRunCostStats(t *testing.T) {
	s, _ := newTestServer(t)
	dataDir := s.cfg.Data.DataDir
	now := s.now()

	// Seed the prompt key so the "plan" phase group has content. The meta
	// dirs are created lazily by writeAPITestRunStats below, so create them
	// first here.
	for _, seed := range []struct {
		n      int
		prompt string
	}{{21, "plan"}, {22, "code"}} {
		dir := filepath.Join(dataDir, "demo", "issues", strconv.Itoa(seed.n)+MetaSuffix)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := meta.New(dir).Set("prompt", seed.prompt); err != nil {
			t.Fatal(err)
		}
	}

	writeAPITestRunStats(t, dataDir, "demo", 21, now.Add(-2*time.Hour), now.Add(-2*time.Hour+3*time.Minute), 200_000, 10_000)
	writeAPITestRunStats(t, dataDir, "demo", 22, now.Add(-30*time.Minute), now.Add(-25*time.Minute), 5_000, 500)

	w := authedAPI(t, s, http.MethodGet, "/api/v1/stats/runs", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	var got apiv1.RunCostStatsView
	decode(t, w, &got)
	if got.DaysWindow != 30 {
		t.Errorf("DaysWindow=%d, want 30 (default)", got.DaysWindow)
	}
	if got.TotalRuns != 2 {
		t.Errorf("TotalRuns=%d, want 2", got.TotalRuns)
	}
	if got.TotalInput != 205_000 || got.TotalOutput != 10_500 {
		t.Errorf("totals = (in=%d, out=%d), want (205000, 10500)", got.TotalInput, got.TotalOutput)
	}
	if got.TotalCostUSD <= 0 {
		t.Errorf("TotalCostUSD = %.4f, want > 0", got.TotalCostUSD)
	}
	if len(got.TopRuns) != 2 || got.TopRuns[0].IssueNumber != 21 {
		t.Fatalf("TopRuns=%+v, want issue 21 first", got.TopRuns)
	}
	if got.TopRuns[0].Phase != "plan" {
		t.Errorf("TopRuns[0].Phase=%q, want plan", got.TopRuns[0].Phase)
	}
	if len(got.ByLoop) != 1 || got.ByLoop[0].Key != "demo" {
		t.Fatalf("ByLoop=%+v, want single 'demo' entry", got.ByLoop)
	}
	phaseKeys := map[string]bool{}
	for _, g := range got.ByPhase {
		phaseKeys[g.Key] = true
	}
	if !phaseKeys["plan"] || !phaseKeys["code"] {
		t.Errorf("ByPhase=%+v, want plan and code", got.ByPhase)
	}
	// Both seeded runs land in ByIssue: one row per (loop, issue).
	if len(got.ByIssue) != 2 {
		t.Fatalf("ByIssue=%+v, want two rows (one per issue)", got.ByIssue)
	}
	if got.ByIssue[0].IssueNumber != 21 {
		t.Errorf("ByIssue[0].IssueNumber=%d, want 21 (top spender)", got.ByIssue[0].IssueNumber)
	}
	if got.ByIssue[0].LoopName != "demo" {
		t.Errorf("ByIssue[0].LoopName=%q, want demo", got.ByIssue[0].LoopName)
	}
	// Both runs are seeded as success:true — none contribute to the burned-
	// on-failures subtotal (issue #942).
	if got.FailedRuns != 0 {
		t.Errorf("FailedRuns=%d, want 0 (all seeded runs succeeded)", got.FailedRuns)
	}
	if got.FailedCostUSD != 0 {
		t.Errorf("FailedCostUSD=%.4f, want 0", got.FailedCostUSD)
	}
	if len(got.Timeline) != 30 {
		t.Fatalf("Timeline len=%d, want 30", len(got.Timeline))
	}
	today := got.Timeline[len(got.Timeline)-1]
	if today.Runs == 0 {
		t.Errorf("today bucket carries no runs: %+v", today)
	}
}

// writeAPITestRunStats seeds one run-XXXX/run-stats.json under the named issue
// so the token-overview tests can drive aggregation without going through the
// loop runner's writer.
func writeAPITestRunStats(t *testing.T, dataDir, loopName string, n int, start, end time.Time, inTokens, outTokens int) {
	t.Helper()
	metaDir := filepath.Join(dataDir, loopName, "issues", strconv.Itoa(n)+MetaSuffix)
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	st := meta.New(metaDir)
	runDir, err := st.CreateRun(start)
	if err != nil {
		t.Fatal(err)
	}
	body := `{"endTime":"` + end.UTC().Format(time.RFC3339Nano) +
		`","inputTokens":` + strconv.Itoa(inTokens) +
		`,"outputTokens":` + strconv.Itoa(outTokens) +
		`,"success":true}`
	if err := os.WriteFile(filepath.Join(runDir, "run-stats.json"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// writeAPITestIssue seeds one issue NNNN.meta directory with a single
// successful run. Mirrors data_test.go's writeIssue but keeps the API tests
// self-contained.
func writeAPITestIssue(t *testing.T, dataDir, loopName string, n int, prompt string, runStart time.Time) {
	t.Helper()
	metaDir := filepath.Join(dataDir, loopName, "issues", strconv.Itoa(n)+MetaSuffix)
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	st := meta.New(metaDir)
	if err := st.Set("prompt", prompt); err != nil {
		t.Fatal(err)
	}
	runDir, err := st.CreateRun(runStart)
	if err != nil {
		t.Fatal(err)
	}
	// A genuine successful run: an assistant message plus a non-zero
	// output-token count, the evidence ParseResult now requires before it
	// reports Success (issue #590). A bare end_turn with no message and 0
	// tokens would classify as a hollow failure.
	output := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"done"}}}}` + "\n" +
		`{"jsonrpc":"2.0","id":2,"result":{"stopReason":"end_turn","usage":{"inputTokens":12,"outputTokens":8}}}` + "\n"
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(output), 0o644); err != nil {
		t.Fatal(err)
	}
}
