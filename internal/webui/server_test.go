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

	"github.com/guettli/agentloop/internal/metrics"
	"github.com/guettli/agentloop/internal/webui/store"
)

func newTestServer(t *testing.T) (*Server, string) {
	t.Helper()
	loopDir := t.TempDir()
	dataDir := t.TempDir()
	storeDir := t.TempDir()

	// Minimal loop layout so the data layer has something to point at; no UI
	// reads it directly any more, but the webhook handler does.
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

// TestRemovedHTMLRoutesReturn404 guards the clean-slate promise of #255: every
// user-facing HTML route the old server-rendered UI exposed must now be gone.
// The new SPA will own its own routes; until then these paths are
// unrecognised and the default ServeMux responds with 404.
func TestRemovedHTMLRoutesReturn404(t *testing.T) {
	s, _ := newTestServer(t)
	sess, err := s.cfg.Store.NewSession("alice", time.Hour, s.now())
	if err != nil {
		t.Fatal(err)
	}
	paths := []string{
		"/",
		"/login",
		"/register",
		"/loop/demo",
		"/loop/demo/issues",
		"/loop/demo/issue/42",
		"/loop/demo/issue/42/runs",
		"/loop/demo/issue/42/run/run-20260101T000000.000000000Z",
		"/loop/demo/issue/42/run/run-20260101T000000.000000000Z/raw/output.json",
		"/loop/demo/issue/42/tail",
		"/admin/passkeys",
		"/admin/passkeys/approve",
		"/admin/passkeys/reject",
	}
	for _, p := range paths {
		t.Run(p, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, p, nil)
			req.AddCookie(&http.Cookie{Name: SessionCookie, Value: sess.Token})
			w := httptest.NewRecorder()
			s.ServeHTTP(w, req)
			if w.Code != http.StatusNotFound {
				t.Errorf("GET %s status %d, want 404", p, w.Code)
			}
		})
	}
}

// TestRequireAuthReturns401 verifies the middleware now returns a plain 401
// instead of the legacy "303 to /login" redirect — the SPA decides what to do
// with an unauthenticated XHR response, not the server.
func TestRequireAuthReturns401(t *testing.T) {
	s, _ := newTestServer(t)
	called := false
	h := s.requireAuth(func(http.ResponseWriter, *http.Request) { called = true })
	req := httptest.NewRequest(http.MethodGet, "/anything", nil)
	w := httptest.NewRecorder()
	h(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status %d, want 401", w.Code)
	}
	if called {
		t.Fatal("next handler must not run for unauthenticated request")
	}
}

func TestRequireAuthAllowsValidSession(t *testing.T) {
	s, _ := newTestServer(t)
	sess, err := s.cfg.Store.NewSession("alice", time.Hour, s.now())
	if err != nil {
		t.Fatal(err)
	}
	called := false
	h := s.requireAuth(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	})
	req := httptest.NewRequest(http.MethodGet, "/anything", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookie, Value: sess.Token})
	w := httptest.NewRecorder()
	h(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d", w.Code)
	}
	if !called {
		t.Fatal("next handler must run for authenticated request")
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
	if w.Code != http.StatusNoContent {
		t.Fatalf("status %d, want 204", w.Code)
	}
	// Session file must be gone.
	if _, ok, _ := s.cfg.Store.GetSession(sess.Token, s.now()); ok {
		t.Fatal("session not deleted by /logout")
	}
	// Cookie must have been cleared on the response.
	found := false
	for _, c := range w.Result().Cookies() {
		if c.Name == SessionCookie {
			found = true
			if c.MaxAge >= 0 {
				t.Errorf("cookie MaxAge = %d, want negative", c.MaxAge)
			}
		}
	}
	if !found {
		t.Errorf("/logout did not emit a Set-Cookie clearing %q", SessionCookie)
	}
}

// Sanity check: webauthn.User implementation compiles.
var _ webauthn.User = (*store.User)(nil)

// newTestServerWithMetrics builds a test server with a registry pre-seeded
// with one tick so the /metrics endpoint has content to render.
func newTestServerWithMetrics(t *testing.T) (*Server, *metrics.Registry) {
	t.Helper()
	loopDir := t.TempDir()
	dataDir := t.TempDir()
	storeDir := t.TempDir()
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
	reg := metrics.NewRegistry()
	s, err := New(Config{
		RPID:    "localhost",
		Origins: []string{"http://localhost"},
		Data:    NewData(loopDir, dataDir),
		Store:   store.New(storeDir),
		Metrics: reg,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	s.SetClock(func() time.Time { return now })
	return s, reg
}

func TestMetricsEndpointDisabledReturns503(t *testing.T) {
	s, _ := newTestServer(t)
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("/metrics without registry: status %d, want 503", w.Code)
	}
}

func TestMetricsEndpointRendersPrometheusText(t *testing.T) {
	s, reg := newTestServerWithMetrics(t)
	reg.RecordTick("demo", metrics.Snapshot{
		Started:    2,
		FinishedOK: 1,
		Inputs:     map[string]int{"loop/plan": 3},
	}, 250*time.Millisecond, time.Unix(1700000000, 0), nil)

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("/metrics: status %d", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") || !strings.Contains(ct, "version=0.0.4") {
		t.Errorf("/metrics Content-Type: %q", ct)
	}
	body := w.Body.String()
	for _, want := range []string{
		`# TYPE agentloop_tick_started_total counter`,
		`agentloop_tick_started_total{loop="demo"} 2`,
		`agentloop_tick_finished_ok_total{loop="demo"} 1`,
		`# TYPE agentloop_tick_input_total counter`,
		`agentloop_tick_input_total{loop="demo",label="loop/plan"} 3`,
		`# TYPE agentloop_build_info gauge`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("/metrics missing %q in body:\n%s", want, body)
		}
	}
}
