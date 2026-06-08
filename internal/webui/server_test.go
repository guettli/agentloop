package webui

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-webauthn/webauthn/webauthn"

	"github.com/guettli/agentloop/internal/webui/store"
)

func newTestServer(t *testing.T) (*Server, string) {
	t.Helper()
	loopDir := t.TempDir()
	dataDir := t.TempDir()
	storeDir := t.TempDir()

	// Minimal loop layout so the dashboard renders something.
	if err := os.MkdirAll(filepath.Join(loopDir, "demo", "prompts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(loopDir, "demo", "config.yaml"),
		[]byte("repoURL: https://example.com/x/y\nusernames: [alice]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(loopDir, "demo", "prompts", "plan.md"),
		[]byte("---\ninputLabel: loop/plan\ninProcessLabel: loop/plan-in-process\noutputLabel: loop/plan-done\n---\nBody.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	s, err := New(Config{
		RPID:    "localhost",
		Origins: []string{"http://localhost"},
		Data:    NewData(loopDir, dataDir),
		Store:   store.New(storeDir),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	s.SetClock(func() time.Time { return now })
	return s, storeDir
}

func TestUnauthenticatedRedirectsToLogin(t *testing.T) {
	s, _ := newTestServer(t)
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusSeeOther {
		t.Fatalf("/ unauthenticated: status %d, want 303", w.Code)
	}
	if loc := w.Header().Get("Location"); loc != "/login" {
		t.Fatalf("Location: %q, want /login", loc)
	}
}

func TestLoginPageRenders(t *testing.T) {
	s, _ := newTestServer(t)
	req := httptest.NewRequest(http.MethodGet, "/login", nil)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("/login: status %d", w.Code)
	}
	body := w.Body.String()
	for _, want := range []string{"<title>Sign in", "Sign in with passkey", "bootstrap@5.3.3", "htmx.org"} {
		if !strings.Contains(body, want) {
			t.Errorf("/login: missing %q", want)
		}
	}
}

func TestRegisterPageRenders(t *testing.T) {
	s, _ := newTestServer(t)
	req := httptest.NewRequest(http.MethodGet, "/register", nil)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("/register: status %d", w.Code)
	}
	if !strings.Contains(w.Body.String(), "Create passkey") {
		t.Fatalf("/register body missing expected text:\n%s", w.Body.String())
	}
}

// TestDashboardAfterLoginShowsLoops issues a session cookie out-of-band (the
// full WebAuthn flow needs a real browser) and verifies the dashboard renders
// the configured loop.
func TestDashboardAfterLoginShowsLoops(t *testing.T) {
	s, _ := newTestServer(t)
	sess, err := s.cfg.Store.NewSession("alice", time.Hour, s.now())
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookie, Value: sess.Token})
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("/: status %d", w.Code)
	}
	body := w.Body.String()
	for _, want := range []string{"Dashboard", "demo", "https://example.com/x/y", "Signed in as", "alice"} {
		if !strings.Contains(body, want) {
			t.Errorf("/: missing %q in body:\n%s", want, body)
		}
	}
}

func TestRegisterBeginCreatesPendingChallenge(t *testing.T) {
	s, _ := newTestServer(t)
	req := httptest.NewRequest(http.MethodPost, "/auth/register/begin",
		strings.NewReader(`{"username":"alice","displayName":"Alice"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("Content-Type %q", ct)
	}
	// A transient cookie must have been set, naming a real challenge record.
	var sid string
	for _, c := range w.Result().Cookies() {
		if c.Name == TransientCookie {
			sid = c.Value
		}
	}
	if sid == "" {
		t.Fatal("no transient cookie set")
	}
	tr, ok, err := s.cfg.Store.PopTransient(sid, s.now())
	if err != nil || !ok {
		t.Fatalf("PopTransient: ok=%v err=%v", ok, err)
	}
	if tr.Username == "" {
		t.Fatal("transient.Username must carry the pending user blob")
	}
}

func TestRegisterBeginValidatesUsername(t *testing.T) {
	s, _ := newTestServer(t)
	req := httptest.NewRequest(http.MethodPost, "/auth/register/begin",
		strings.NewReader(`{"username":"has space","displayName":"X"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid username, got %d", w.Code)
	}
}

func TestRegisterBeginRejectsTakenUsername(t *testing.T) {
	s, _ := newTestServer(t)
	id, _ := store.NewUserHandle()
	if err := s.cfg.Store.SaveUser(&store.User{ID: id, Name: "alice", DisplayName: "Alice", CreatedAt: s.now()}); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/auth/register/begin",
		strings.NewReader(`{"username":"alice","displayName":"Alice"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusConflict {
		t.Fatalf("status %d, want 409", w.Code)
	}
}

func TestRegisterBeginRejectsPendingDuplicate(t *testing.T) {
	s, _ := newTestServer(t)
	id, _ := store.NewUserHandle()
	if err := s.cfg.Store.SavePending(&store.Pending{
		User:      store.User{ID: id, Name: "alice", DisplayName: "Alice", CreatedAt: s.now()},
		CreatedAt: s.now(),
	}); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/auth/register/begin",
		strings.NewReader(`{"username":"alice","displayName":"Alice"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusConflict {
		t.Fatalf("status %d, want 409", w.Code)
	}
}

func TestLogoutClearsSession(t *testing.T) {
	s, _ := newTestServer(t)
	sess, err := s.cfg.Store.NewSession("alice", time.Hour, s.now())
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/logout", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookie, Value: sess.Token})
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusSeeOther {
		t.Fatalf("status %d, want 303", w.Code)
	}
	// Session file must be gone.
	if _, ok, _ := s.cfg.Store.GetSession(sess.Token, s.now()); ok {
		t.Fatal("session not deleted by /logout")
	}
}

// TestLoopPartial verifies the htmx partial endpoint that the loop page polls.
// With no issues on disk, the partial must render a helpful empty state that
// links to the README — see issue #148.
func TestLoopPartial(t *testing.T) {
	s, _ := newTestServer(t)
	sess, err := s.cfg.Store.NewSession("alice", time.Hour, s.now())
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/loop/demo/issues", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookie, Value: sess.Token})
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("/loop/demo/issues: %d", w.Code)
	}
	if w.Header().Get("Content-Type") == "" {
		t.Fatal("partial returned no Content-Type")
	}
	body := w.Body.String()
	for _, want := range []string{
		"No per-issue runtime data yet",
		"InputLabel",
		"https://github.com/guettli/agentloop#label-state-machine",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("empty-state partial missing %q in body:\n%s", want, body)
		}
	}
}

// TestDashboardEmptyState verifies a fresh install with no loops shows
// onboarding guidance pointing at the README — see issue #148.
func TestDashboardEmptyState(t *testing.T) {
	loopDir := t.TempDir()
	dataDir := t.TempDir()
	storeDir := t.TempDir()
	s, err := New(Config{
		RPID:    "localhost",
		Origins: []string{"http://localhost"},
		Data:    NewData(loopDir, dataDir),
		Store:   store.New(storeDir),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	s.SetClock(func() time.Time { return now })

	sess, err := s.cfg.Store.NewSession("alice", time.Hour, s.now())
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookie, Value: sess.Token})
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("/: status %d", w.Code)
	}
	body := w.Body.String()
	for _, want := range []string{
		"No loops yet",
		"agentloop init",
		"https://github.com/guettli/agentloop#running",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("dashboard empty state missing %q in body:\n%s", want, body)
		}
	}
}

// TestIssueEmptyStateNoRuns verifies the issue page shows onboarding guidance
// when an issue meta directory exists but has no runs yet — see issue #148.
func TestIssueEmptyStateNoRuns(t *testing.T) {
	s, _ := newTestServer(t)
	// Create an empty meta directory so the issue page renders without runs.
	metaDir := filepath.Join(s.cfg.Data.DataDir, "demo", "issues", "42.meta")
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatal(err)
	}

	sess, err := s.cfg.Store.NewSession("alice", time.Hour, s.now())
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/loop/demo/issue/42", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookie, Value: sess.Token})
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("/loop/demo/issue/42: status %d", w.Code)
	}
	body := w.Body.String()
	for _, want := range []string{
		"No runs recorded yet",
		"InputLabel",
		"https://github.com/guettli/agentloop#loop",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("issue empty state missing %q in body:\n%s", want, body)
		}
	}
}

// TestPartialThenFullPage verifies that executing a partial template (which does not use layout)
// does not prevent subsequent full page rendering from executing (the template clone bug).
func TestPartialThenFullPage(t *testing.T) {
	s, _ := newTestServer(t)
	sess, err := s.cfg.Store.NewSession("alice", time.Hour, s.now())
	if err != nil {
		t.Fatal(err)
	}

	// 1. Call the partial endpoint (which executes the partial template)
	req1 := httptest.NewRequest(http.MethodGet, "/loop/demo/issues", nil)
	req1.AddCookie(&http.Cookie{Name: SessionCookie, Value: sess.Token})
	w1 := httptest.NewRecorder()
	s.ServeHTTP(w1, req1)
	if w1.Code != http.StatusOK {
		t.Fatalf("partial endpoint failed: status %d", w1.Code)
	}

	// 2. Call a full page endpoint that calls renderPage (which clones s.templates)
	req2 := httptest.NewRequest(http.MethodGet, "/", nil)
	req2.AddCookie(&http.Cookie{Name: SessionCookie, Value: sess.Token})
	w2 := httptest.NewRecorder()
	s.ServeHTTP(w2, req2)
	if w2.Code != http.StatusOK {
		t.Fatalf("full page endpoint failed after partial: status %d", w2.Code)
	}

	body := w2.Body.String()
	if body == "" {
		t.Fatal("full page endpoint returned empty body")
	}
	if !strings.Contains(body, "Dashboard") {
		t.Fatalf("full page response does not contain 'Dashboard': %q", body)
	}
}

// TestBuildFooterRendersOnEveryPage verifies the version/uptime footer is
// emitted on both an unauthenticated page (login) and an authenticated page
// (dashboard), so an operator can always read which build is running.
func TestBuildFooterRendersOnEveryPage(t *testing.T) {
	s, _ := newTestServer(t)
	sess, err := s.cfg.Store.NewSession("alice", time.Hour, s.now())
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name   string
		path   string
		cookie *http.Cookie
	}{
		{name: "login", path: "/login"},
		{name: "register", path: "/register"},
		{name: "dashboard", path: "/", cookie: &http.Cookie{Name: SessionCookie, Value: sess.Token}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, c.path, nil)
			if c.cookie != nil {
				req.AddCookie(c.cookie)
			}
			w := httptest.NewRecorder()
			s.ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				t.Fatalf("status %d", w.Code)
			}
			body := w.Body.String()
			for _, want := range []string{`id="build-footer"`, "agentloop", "started", "up "} {
				if !strings.Contains(body, want) {
					t.Errorf("missing %q in footer; body:\n%s", want, body)
				}
			}
		})
	}
}

// TestBuildViewUptimeReflectsClock verifies the BuildView's uptime is derived
// from Server.now so tests can pin it deterministically.
func TestBuildViewUptimeReflectsClock(t *testing.T) {
	s, _ := newTestServer(t)
	bv := s.buildView()
	if bv.Version == "" {
		t.Error("Version must not be empty")
	}
	if bv.UptimeDisplay == "" {
		t.Error("UptimeDisplay must not be empty")
	}
	if bv.Copy == "" {
		t.Error("Copy must contain a copy-pasteable summary")
	}
	if !strings.Contains(bv.Copy, "agentloop") {
		t.Errorf("Copy = %q, must mention agentloop", bv.Copy)
	}
}

// Sanity check: webauthn.User implementation compiles.
var _ webauthn.User = (*store.User)(nil)

// TestIssueURL covers issue-link construction for the common cases plus a
// trailing slash on RepoURL (operators sometimes paste one in config.yaml).
func TestIssueURL(t *testing.T) {
	cases := []struct {
		name    string
		repoURL string
		n       int
		want    string
	}{
		{"github", "https://github.com/guettli/agentloop", 135, "https://github.com/guettli/agentloop/issues/135"},
		{"trailing slash", "https://github.com/guettli/agentloop/", 7, "https://github.com/guettli/agentloop/issues/7"},
		{"empty repo url", "", 1, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := issueURL(c.repoURL, c.n); got != c.want {
				t.Errorf("issueURL(%q, %d) = %q, want %q", c.repoURL, c.n, got, c.want)
			}
		})
	}
}

// TestLoopPartialRendersForgeLinks seeds a NNNN.meta directory with the
// plan-pr-* and code-pr-* keys and asserts the partial renders the
// source-of-truth issue link plus both PR links — see issue #135.
func TestLoopPartialRendersForgeLinks(t *testing.T) {
	s, _ := newTestServer(t)
	metaDir := filepath.Join(s.cfg.Data.DataDir, "demo", "issues", "42.meta")
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, kv := range []struct{ k, v string }{
		{"plan-pr-number", "111"},
		{"plan-pr-url", "https://example.com/x/y/pull/111"},
		{"code-pr-number", "222"},
		{"code-pr-url", "https://example.com/x/y/pull/222"},
	} {
		if err := os.WriteFile(filepath.Join(metaDir, kv.k), []byte(kv.v), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	sess, err := s.cfg.Store.NewSession("alice", time.Hour, s.now())
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/loop/demo/issues", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookie, Value: sess.Token})
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("/loop/demo/issues: %d", w.Code)
	}
	body := w.Body.String()
	for _, want := range []string{
		`href="https://example.com/x/y/issues/42"`,
		`target="_blank"`,
		`https://example.com/x/y/pull/111`,
		`plan PR #111`,
		`https://example.com/x/y/pull/222`,
		`PR #222`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("loop partial missing %q in body:\n%s", want, body)
		}
	}
}

// TestIssuePageRendersForgeLinks asserts the issue detail page exposes
// the forge issue link and the recorded PR links — see issue #135.
func TestIssuePageRendersForgeLinks(t *testing.T) {
	s, _ := newTestServer(t)
	metaDir := filepath.Join(s.cfg.Data.DataDir, "demo", "issues", "42.meta")
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, kv := range []struct{ k, v string }{
		{"plan-pr-number", "111"},
		{"plan-pr-url", "https://example.com/x/y/pull/111"},
		{"code-pr-number", "222"},
		{"code-pr-url", "https://example.com/x/y/pull/222"},
	} {
		if err := os.WriteFile(filepath.Join(metaDir, kv.k), []byte(kv.v), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	sess, err := s.cfg.Store.NewSession("alice", time.Hour, s.now())
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/loop/demo/issue/42", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookie, Value: sess.Token})
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("/loop/demo/issue/42: %d", w.Code)
	}
	body := w.Body.String()
	for _, want := range []string{
		`href="https://example.com/x/y/issues/42"`,
		`view on forge`,
		`href="https://example.com/x/y/pull/111"`,
		`>#111`,
		`href="https://example.com/x/y/pull/222"`,
		`>#222`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("issue page missing %q in body:\n%s", want, body)
		}
	}
}

// TestLoopPartialIssueLinkWithoutPRs verifies the forge issue link still
// renders when no PRs have been recorded for this issue.
func TestLoopPartialIssueLinkWithoutPRs(t *testing.T) {
	s, _ := newTestServer(t)
	metaDir := filepath.Join(s.cfg.Data.DataDir, "demo", "issues", "7.meta")
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatal(err)
	}

	sess, err := s.cfg.Store.NewSession("alice", time.Hour, s.now())
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/loop/demo/issues", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookie, Value: sess.Token})
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("/loop/demo/issues: %d", w.Code)
	}
	body := w.Body.String()
	if !strings.Contains(body, `href="https://example.com/x/y/issues/7"`) {
		t.Errorf("loop partial missing forge issue link in body:\n%s", body)
	}
	// No PRs recorded -> Links cell renders the placeholder dash.
	if strings.Contains(body, "plan PR #") || strings.Contains(body, "pull/") {
		t.Errorf("loop partial unexpectedly contains PR link in body:\n%s", body)
	}
}
