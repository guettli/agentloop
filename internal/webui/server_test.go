package webui

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-webauthn/webauthn/webauthn"

	"github.com/guettli/agentloop/internal/lock"
	"github.com/guettli/agentloop/internal/meta"
	"github.com/guettli/agentloop/internal/metrics"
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
	for _, want := range []string{
		"Dashboard", "demo", "https://example.com/x/y", "Signed in as", "alice",
		// summary strip (issue #137): a loop with no issues renders as green
		// and the four named buckets are always present.
		"summary-strip-green", "All loops",
		"running", "awaiting CI", "failed (24h)", "done",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("/: missing %q in body:\n%s", want, body)
		}
	}
}

// TestDashboardSummaryRedOnFailure seeds a fresh failure on disk and asserts
// the dashboard's summary strip turns red and the per-loop strip reports the
// failure count.
func TestDashboardSummaryRedOnFailure(t *testing.T) {
	s, _ := newTestServer(t)
	// Seed a single failed run under the demo loop.
	dataDir := s.cfg.Data.DataDir
	writeIssue(t, dataDir, "demo", 7, issueFixture{
		prompt:    "plan",
		runStart:  s.now().Add(-2 * time.Hour),
		runOutput: `{"jsonrpc":"2.0","id":2,"error":{"message":"boom"}}` + "\n",
	})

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
	for _, want := range []string{"summary-strip-red", "1</span> failed (24h)"} {
		if !strings.Contains(body, want) {
			t.Errorf("/: missing %q in body:\n%s", want, body)
		}
	}
}

// TestLoopPartialIncludesSummary verifies the htmx partial that refreshes the
// loop page also re-renders the per-loop summary strip — otherwise a failure
// that just appeared would not show up until the user reloaded the page.
func TestLoopPartialIncludesSummary(t *testing.T) {
	s, _ := newTestServer(t)
	dataDir := s.cfg.Data.DataDir
	writeIssue(t, dataDir, "demo", 8, issueFixture{
		prompt:    "plan",
		runStart:  s.now().Add(-30 * time.Minute),
		runOutput: `{"jsonrpc":"2.0","id":2,"result":{"stopReason":"end_turn"}}` + "\n",
	})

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
	for _, want := range []string{"summary-strip-green", "1</span> done"} {
		if !strings.Contains(body, want) {
			t.Errorf("partial missing %q in body:\n%s", want, body)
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

// TestRelTimeBuckets covers each branch of the relative-time formatter so a
// future change to the bucket boundaries shows up as a failing test rather
// than a subtly wrong label in the UI.
func TestRelTimeBuckets(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	s, _ := newTestServer(t)
	s.SetClock(func() time.Time { return now })

	cases := []struct {
		name string
		t    time.Time
		want string
	}{
		{"zero", time.Time{}, ""},
		{"5s_ago", now.Add(-5 * time.Second), "just now"},
		{"59s_ago", now.Add(-59 * time.Second), "just now"},
		{"1m_ago", now.Add(-time.Minute), "1 min ago"},
		{"5m_ago", now.Add(-5 * time.Minute), "5 min ago"},
		{"59m_ago", now.Add(-59 * time.Minute), "59 min ago"},
		{"1h_ago", now.Add(-time.Hour), "1 h ago"},
		{"2h_ago", now.Add(-2 * time.Hour), "2 h ago"},
		{"23h_ago", now.Add(-23 * time.Hour), "23 h ago"},
		{"yesterday", now.Add(-30 * time.Hour), "yesterday"},
		{"3_days_ago", now.Add(-3 * 24 * time.Hour), "3 days ago"},
		{"1_week_ago", now.Add(-8 * 24 * time.Hour), "1 week ago"},
		{"3_weeks_ago", now.Add(-22 * 24 * time.Hour), "3 weeks ago"},
		{"old", now.Add(-60 * 24 * time.Hour), "2026-04-02"},
		{"future_30s", now.Add(30 * time.Second), "just now"},
		{"future_5m", now.Add(5 * time.Minute), "in 5 min"},
		{"future_2h", now.Add(2 * time.Hour), "in 2 h"},
		{"future_tomorrow", now.Add(30 * time.Hour), "tomorrow"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := s.relTime(tc.t); got != tc.want {
				t.Errorf("relTime(%s) = %q, want %q", tc.t.Format(time.RFC3339), got, tc.want)
			}
		})
	}
}

// TestUtcAndIsoStamp verifies the two stamps used in the tooltip and the
// <time datetime=…> attribute. Browsers parse the latter to derive the
// viewer's local time, so the format must be RFC3339-with-Z.
func TestUtcAndIsoStamp(t *testing.T) {
	tm := time.Date(2026, 1, 15, 12, 34, 56, 0, time.UTC)
	if got := utcStamp(tm); got != "2026-01-15 12:34:56 UTC" {
		t.Errorf("utcStamp = %q", got)
	}
	if got := isoStamp(tm); got != "2026-01-15T12:34:56Z" {
		t.Errorf("isoStamp = %q", got)
	}
	// A non-UTC input must be normalised to UTC.
	loc := time.FixedZone("CET", 3600)
	if got := utcStamp(time.Date(2026, 1, 15, 13, 34, 56, 0, loc)); got != "2026-01-15 12:34:56 UTC" {
		t.Errorf("utcStamp(non-UTC) = %q", got)
	}
	if got := utcStamp(time.Time{}); got != "" {
		t.Errorf("utcStamp(zero) = %q, want empty", got)
	}
	if got := isoStamp(time.Time{}); got != "" {
		t.Errorf("isoStamp(zero) = %q, want empty", got)
	}
}

// TestLoopPartialRendersRelativeTimestamp seeds one issue with a known
// latest-run start and asserts the issues partial emits a <time> element
// with the canonical relative label, RFC3339 datetime attribute, and
// human-readable UTC tooltip — replacing the raw time.Time stringification
// that used to show up as a tooltip.
func TestLoopPartialRendersRelativeTimestamp(t *testing.T) {
	s, _ := newTestServer(t)
	now := s.now()
	runStart := now.Add(-5 * time.Minute)

	metaDir := filepath.Join(s.cfg.Data.DataDir, "demo", "issues", "42.meta")
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := meta.New(metaDir).CreateRun(runStart); err != nil {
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
		t.Fatalf("status %d", w.Code)
	}
	body := w.Body.String()
	for _, want := range []string{
		`class="relative-time"`,
		`datetime="` + runStart.UTC().Format(time.RFC3339) + `"`,
		`title="` + runStart.UTC().Format("2006-01-02 15:04:05 UTC") + `"`,
		`>5 min ago<`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("partial body missing %q. Body:\n%s", want, body)
		}
	}
}

// TestIssuePageRendersRelativeTimestamp verifies the per-issue accordion
// header carries the relative-time element rather than the legacy
// "2006-01-02 15:04:05 UTC" string.
func TestIssuePageRendersRelativeTimestamp(t *testing.T) {
	s, _ := newTestServer(t)
	now := s.now()
	runStart := now.Add(-2 * time.Hour)

	metaDir := filepath.Join(s.cfg.Data.DataDir, "demo", "issues", "42.meta")
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := meta.New(metaDir).CreateRun(runStart); err != nil {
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
		t.Fatalf("status %d", w.Code)
	}
	body := w.Body.String()
	for _, want := range []string{
		`class="relative-time"`,
		`>2 h ago<`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("issue page missing %q. Body:\n%s", want, body)
		}
	}
	// The legacy raw UTC string must no longer appear as plain text outside
	// of the tooltip's title attribute.
	legacy := runStart.UTC().Format("2006-01-02 15:04:05 UTC")
	idx := strings.Index(body, legacy)
	if idx == -1 {
		t.Fatalf("expected %q to appear in tooltip, got nowhere", legacy)
	}
	// It should appear immediately after `title="` — i.e. inside the
	// tooltip, not as the visible timestamp.
	if !strings.Contains(body, `title="`+legacy+`"`) {
		t.Errorf("expected %q to appear only inside title= attribute. Body:\n%s", legacy, body)
	}
}

// seedRuns creates n run directories under loop/issue, each with a distinct
// minute-offset start time so RunStarts returns them in chronological order.
// The returned slice carries the start times, oldest first; the newest run
// matches starts[n-1].
func seedRuns(t *testing.T, s *Server, loopName string, issueNumber, n int) []time.Time {
	t.Helper()
	metaDir := filepath.Join(s.cfg.Data.DataDir, loopName, "issues", strconv.Itoa(issueNumber)+MetaSuffix)
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	starts := make([]time.Time, n)
	for i := 0; i < n; i++ {
		// One minute apart starting two hours ago so the newest is still safely
		// in the past relative to s.now (avoids "in 5 min" relative labels).
		starts[i] = s.now().Add(-2*time.Hour + time.Duration(i)*time.Minute)
		if _, err := meta.New(metaDir).CreateRun(starts[i]); err != nil {
			t.Fatal(err)
		}
	}
	return starts
}

// TestIssuePageBoundsRuns verifies the issue detail page only renders the
// first DefaultRunPageSize runs and offers a "Show older runs" button for
// the remainder — see #141.
func TestIssuePageBoundsRuns(t *testing.T) {
	s, _ := newTestServer(t)
	seedRuns(t, s, "demo", 42, 12)

	sess, err := s.cfg.Store.NewSession("alice", time.Hour, s.now())
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/loop/demo/issue/42", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookie, Value: sess.Token})
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d", w.Code)
	}
	body := w.Body.String()
	if got, want := strings.Count(body, `class="accordion-item"`), DefaultRunPageSize; got != want {
		t.Errorf("accordion items = %d, want %d. Body:\n%s", got, want, body)
	}
	wantRemaining := 12 - DefaultRunPageSize
	want := fmt.Sprintf("Show older runs (%d more)", wantRemaining)
	if !strings.Contains(body, want) {
		t.Errorf("missing %q. Body:\n%s", want, body)
	}
	if !strings.Contains(body, `id="show-older-runs"`) {
		t.Errorf("missing show-older-runs button. Body:\n%s", body)
	}
	if !strings.Contains(body, `hx-get="/loop/demo/issue/42/runs?offset=5"`) {
		t.Errorf("show-older-runs button missing hx-get. Body:\n%s", body)
	}
}

// TestRunPageRendersTranscript writes one run with a realistic ACP stream
// (thought, tool call + update, agent message, terminal result) and asserts
// the run page renders each entry kind, the raw-file links, and the result
// badge.
func TestRunPageRendersTranscript(t *testing.T) {
	s, _ := newTestServer(t)
	runStart := s.now().Add(-15 * time.Minute)
	stream := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"thinking"}}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"_meta":{"claudeCode":{"toolName":"Bash"}},"toolCallId":"t1","sessionUpdate":"tool_call","rawInput":{},"status":"pending","title":"Terminal"}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"_meta":{"claudeCode":{"toolName":"Bash"}},"toolCallId":"t1","sessionUpdate":"tool_call_update","rawInput":{"command":"ls"},"status":"completed","title":"ls","content":[{"type":"content","content":{"type":"text","text":"a\nb"}}]}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"All done."}}}}
{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn","usage":{"inputTokens":11,"outputTokens":22}}}
`
	dataDir := s.cfg.Data.DataDir
	writeIssue(t, dataDir, "demo", 42, issueFixture{
		prompt:    "plan",
		runStart:  runStart,
		runOutput: stream,
	})

	// Also drop a stub prompt.md and stderr so the "raw files" row gets links
	// instead of "(missing)" placeholders.
	runDir := filepath.Join(dataDir, "demo", "issues", "42.meta",
		"run-"+runStart.UTC().Format("20060102T150405.000000000")+"Z")
	if err := os.WriteFile(filepath.Join(runDir, "prompt.md"), []byte("# prompt"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDir, "stderr"), []byte("warn"), 0o644); err != nil {
		t.Fatal(err)
	}

	sess, err := s.cfg.Store.NewSession("alice", time.Hour, s.now())
	if err != nil {
		t.Fatal(err)
	}
	runName := filepath.Base(runDir)
	req := httptest.NewRequest(http.MethodGet, "/loop/demo/issue/42/run/"+runName, nil)
	req.AddCookie(&http.Cookie{Name: SessionCookie, Value: sess.Token})
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	for _, want := range []string{
		runName,             // breadcrumb / heading
		"text-bg-success",   // success badge
		"end_turn",          // stop reason
		"11 in / 22 out",    // tokens
		">thinking<",        // thought entry rendered
		"<code>Bash</code>", // tool name shown
		">ls<",              // tool title/preview
		">All done.<",       // final agent message
		"raw/output.json",   // raw link
		"raw/prompt.md",     // raw link
		"raw/stderr",        // raw link
		`id="entry-0"`,      // accordion ids present
	} {
		if !strings.Contains(body, want) {
			t.Errorf("run page missing %q; body:\n%s", want, body)
		}
	}
}

// TestIssuePageNoButtonWhenSmall verifies the button is absent when the issue
// has at most DefaultRunPageSize runs.
func TestIssuePageNoButtonWhenSmall(t *testing.T) {
	s, _ := newTestServer(t)
	seedRuns(t, s, "demo", 42, 3)

	sess, err := s.cfg.Store.NewSession("alice", time.Hour, s.now())
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/loop/demo/issue/42", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookie, Value: sess.Token})
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d", w.Code)
	}
	body := w.Body.String()
	if got, want := strings.Count(body, `class="accordion-item"`), 3; got != want {
		t.Errorf("accordion items = %d, want %d", got, want)
	}
	if strings.Contains(body, `id="show-older-runs"`) {
		t.Errorf("did not expect show-older-runs button. Body:\n%s", body)
	}
}

// TestIssueRunsPartial calls the lazy-load endpoint after a hypothetical
// click on "Show older runs". It should return only the remaining runs and
// emit an OOB-swapped empty replacement that removes the button.
func TestIssueRunsPartial(t *testing.T) {
	s, _ := newTestServer(t)
	seedRuns(t, s, "demo", 42, 12)

	sess, err := s.cfg.Store.NewSession("alice", time.Hour, s.now())
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/loop/demo/issue/42/runs?offset=5", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookie, Value: sess.Token})
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d", w.Code)
	}
	body := w.Body.String()
	// 7 remaining accordion items, none expanded.
	if got, want := strings.Count(body, `class="accordion-item"`), 7; got != want {
		t.Errorf("accordion items = %d, want %d. Body:\n%s", got, want, body)
	}
	// None of the lazily-loaded items should render with the accordion body
	// pre-expanded — that "first item expanded" behavior is reserved for the
	// latest run on the initial page render.
	if strings.Contains(body, "collapse show") {
		t.Errorf("lazily-loaded items must not be auto-expanded. Body:\n%s", body)
	}
	// The OOB marker must remove the button — empty span with the same id.
	if !strings.Contains(body, `<span id="show-older-runs" hx-swap-oob="true"></span>`) {
		t.Errorf("expected OOB marker removing the button. Body:\n%s", body)
	}
}

// TestIssueRunsPartialMidRange verifies a request with a limit smaller than
// the remaining runs returns the requested slice and a refreshed "Show older
// runs" button with the updated offset and count.
func TestIssueRunsPartialMidRange(t *testing.T) {
	s, _ := newTestServer(t)
	seedRuns(t, s, "demo", 42, 20)

	sess, err := s.cfg.Store.NewSession("alice", time.Hour, s.now())
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/loop/demo/issue/42/runs?offset=5&limit=10", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookie, Value: sess.Token})
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d", w.Code)
	}
	body := w.Body.String()
	if got, want := strings.Count(body, `class="accordion-item"`), 10; got != want {
		t.Errorf("accordion items = %d, want %d", got, want)
	}
	// 20 total - 5 already shown - 10 in this batch = 5 left after this batch.
	for _, want := range []string{
		"Show older runs (5 more)",
		`hx-get="/loop/demo/issue/42/runs?offset=15"`,
		`hx-swap-oob="true"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q. Body:\n%s", want, body)
		}
	}
}

// TestIssueRunsPartialClampsLimit verifies a hand-crafted limit cannot make
// the server read more runs than MaxRunPageSize per request.
func TestIssueRunsPartialClampsLimit(t *testing.T) {
	s, _ := newTestServer(t)
	// Seed MaxRunPageSize+10 runs so the clamp is observable.
	total := MaxRunPageSize + 10
	seedRuns(t, s, "demo", 42, total)

	sess, err := s.cfg.Store.NewSession("alice", time.Hour, s.now())
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/loop/demo/issue/42/runs?offset=5&limit=999", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookie, Value: sess.Token})
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d", w.Code)
	}
	body := w.Body.String()
	if got := strings.Count(body, `class="accordion-item"`); got != MaxRunPageSize {
		t.Errorf("accordion items = %d, want %d (clamped)", got, MaxRunPageSize)
	}
}

// TestRunPageMissing returns 404 when the run directory doesn't exist or the
// name fails validation (path traversal guard).
func TestRunPageMissing(t *testing.T) {
	s, _ := newTestServer(t)
	dataDir := s.cfg.Data.DataDir
	writeIssue(t, dataDir, "demo", 42, issueFixture{prompt: "plan"})
	sess, err := s.cfg.Store.NewSession("alice", time.Hour, s.now())
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		path string
	}{
		{"unknown run", "/loop/demo/issue/42/run/run-20260101T000000.000000000Z"},
		{"bad run name", "/loop/demo/issue/42/run/not-a-run"},
		{"unknown issue", "/loop/demo/issue/99/run/run-20260101T000000.000000000Z"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, c.path, nil)
			req.AddCookie(&http.Cookie{Name: SessionCookie, Value: sess.Token})
			w := httptest.NewRecorder()
			s.ServeHTTP(w, req)
			if w.Code != http.StatusNotFound {
				t.Errorf("status %d, want 404", w.Code)
			}
		})
	}
}

// TestRunRawAllowList verifies the raw endpoint serves only the whitelisted
// files (output.json, prompt.md, stderr) and rejects everything else —
// agent.lock, ../etc, agent-config.yaml — even when those files exist on disk.
func TestRunRawAllowList(t *testing.T) {
	s, _ := newTestServer(t)
	runStart := s.now().Add(-time.Minute)
	dataDir := s.cfg.Data.DataDir
	writeIssue(t, dataDir, "demo", 42, issueFixture{
		prompt:    "plan",
		runStart:  runStart,
		runOutput: `{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn"}}` + "\n",
	})
	runDir := filepath.Join(dataDir, "demo", "issues", "42.meta",
		"run-"+runStart.UTC().Format("20060102T150405.000000000")+"Z")
	if err := os.WriteFile(filepath.Join(runDir, "prompt.md"), []byte("# prompt"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Drop a file that exists but is NOT on the allow list.
	if err := os.WriteFile(filepath.Join(runDir, "secret"), []byte("nope"), 0o644); err != nil {
		t.Fatal(err)
	}

	sess, err := s.cfg.Store.NewSession("alice", time.Hour, s.now())
	if err != nil {
		t.Fatal(err)
	}
	runName := filepath.Base(runDir)
	base := "/loop/demo/issue/42/run/" + runName + "/raw/"

	// Allowed file → 200 with the actual contents.
	req := httptest.NewRequest(http.MethodGet, base+"prompt.md", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookie, Value: sess.Token})
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Errorf("prompt.md status %d", w.Code)
	}
	if !strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain") {
		t.Errorf("Content-Type = %q", w.Header().Get("Content-Type"))
	}
	if w.Body.String() != "# prompt" {
		t.Errorf("body = %q", w.Body.String())
	}

	// Non-allowed file present on disk → 404.
	req = httptest.NewRequest(http.MethodGet, base+"secret", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookie, Value: sess.Token})
	w = httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Errorf("non-whitelisted file status %d, want 404", w.Code)
	}
}

// TestIssuePageLinksToRun verifies the existing issue page now carries a link
// to the per-run transcript page for each run.
func TestIssuePageLinksToRun(t *testing.T) {
	s, _ := newTestServer(t)
	runStart := s.now().Add(-5 * time.Minute)
	dataDir := s.cfg.Data.DataDir
	writeIssue(t, dataDir, "demo", 42, issueFixture{
		prompt:    "plan",
		runStart:  runStart,
		runOutput: `{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn"}}` + "\n",
	})
	runName := "run-" + runStart.UTC().Format("20060102T150405.000000000") + "Z"

	sess, err := s.cfg.Store.NewSession("alice", time.Hour, s.now())
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/loop/demo/issue/42", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookie, Value: sess.Token})
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d", w.Code)
	}
	body := w.Body.String()
	want := "/loop/demo/issue/42/run/" + runName
	if !strings.Contains(body, want) {
		t.Errorf("issue page missing transcript link %q; body:\n%s", want, body)
	}
}

// TestIssueRunsPartialMissingIssue verifies the partial 404s for an issue
// that has no meta directory, mirroring the full-page handler.
func TestIssueRunsPartialMissingIssue(t *testing.T) {
	s, _ := newTestServer(t)
	sess, err := s.cfg.Store.NewSession("alice", time.Hour, s.now())
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/loop/demo/issue/999/runs?offset=0", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookie, Value: sess.Token})
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status %d, want 404", w.Code)
	}
}

// seedPending writes a pending registration with the given username and a
// canned remote address into the store. Tests use it instead of going through
// the full WebAuthn ceremony (which needs a real browser).
func seedPending(t *testing.T, s *Server, name string) {
	t.Helper()
	id, err := store.NewUserHandle()
	if err != nil {
		t.Fatal(err)
	}
	p := &store.Pending{
		User:       store.User{ID: id, Name: name, DisplayName: name, CreatedAt: s.now()},
		CreatedAt:  s.now(),
		RemoteAddr: "203.0.113.5:54321",
	}
	if err := s.cfg.Store.SavePending(p); err != nil {
		t.Fatal(err)
	}
}

// TestAdminPasskeysRequiresAuth verifies the admin page is behind the same
// auth gate as the dashboard.
func TestAdminPasskeysRequiresAuth(t *testing.T) {
	s, _ := newTestServer(t)
	req := httptest.NewRequest(http.MethodGet, "/admin/passkeys", nil)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusSeeOther {
		t.Fatalf("status %d, want 303", w.Code)
	}
	if loc := w.Header().Get("Location"); loc != "/login" {
		t.Fatalf("Location: %q, want /login", loc)
	}
}

// TestAdminPasskeysListsPending seeds two pending registrations and asserts
// the admin page renders their usernames, display names, and remote address.
func TestAdminPasskeysListsPending(t *testing.T) {
	s, _ := newTestServer(t)
	seedPending(t, s, "bob")
	seedPending(t, s, "carol")
	// Also seed one approved user so the "Approved users" section is exercised.
	if id, err := store.NewUserHandle(); err == nil {
		_ = s.cfg.Store.SaveUser(&store.User{ID: id, Name: "alice", DisplayName: "Alice", CreatedAt: s.now()})
	}

	sess, err := s.cfg.Store.NewSession("alice", time.Hour, s.now())
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/admin/passkeys", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookie, Value: sess.Token})
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d", w.Code)
	}
	body := w.Body.String()
	for _, want := range []string{
		"Pending registrations",
		"Approved users",
		">bob<", ">carol<", ">alice<",
		"203.0.113.5:54321",
		`hx-post="/admin/passkeys/approve"`,
		`hx-post="/admin/passkeys/reject"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("admin page missing %q; body:\n%s", want, body)
		}
	}
}

// TestAdminPasskeyApprovePromotes verifies POST approve moves a pending entry
// into the approved set and returns the updated pending-table partial.
func TestAdminPasskeyApprovePromotes(t *testing.T) {
	s, _ := newTestServer(t)
	seedPending(t, s, "bob")

	sess, err := s.cfg.Store.NewSession("alice", time.Hour, s.now())
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/admin/passkeys/approve",
		strings.NewReader("username=bob"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(&http.Cookie{Name: SessionCookie, Value: sess.Token})
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	if u, ok, err := s.cfg.Store.GetUser("bob"); err != nil || !ok || u == nil {
		t.Fatalf("GetUser(bob) ok=%v err=%v", ok, err)
	}
	if _, ok, _ := s.cfg.Store.GetPending("bob"); ok {
		t.Fatal("pending entry not removed after approve")
	}
	// The partial body should reflect the new empty state.
	if !strings.Contains(w.Body.String(), "No pending registrations") {
		t.Errorf("approve response missing empty-state partial:\n%s", w.Body.String())
	}
}

// TestAdminPasskeyRejectRemoves verifies POST reject deletes the pending entry
// without promoting it to an approved user.
func TestAdminPasskeyRejectRemoves(t *testing.T) {
	s, _ := newTestServer(t)
	seedPending(t, s, "bob")

	sess, err := s.cfg.Store.NewSession("alice", time.Hour, s.now())
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/admin/passkeys/reject",
		strings.NewReader("username=bob"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(&http.Cookie{Name: SessionCookie, Value: sess.Token})
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	if _, ok, _ := s.cfg.Store.GetPending("bob"); ok {
		t.Fatal("pending entry not removed after reject")
	}
	if _, ok, _ := s.cfg.Store.GetUser("bob"); ok {
		t.Fatal("reject must not promote to approved user")
	}
}

// TestAdminPasskeyApprove404OnMissing verifies the handlers return 404 when
// the username does not name a pending entry.
func TestAdminPasskeyApprove404OnMissing(t *testing.T) {
	s, _ := newTestServer(t)
	sess, err := s.cfg.Store.NewSession("alice", time.Hour, s.now())
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/admin/passkeys/approve", "/admin/passkeys/reject"} {
		req := httptest.NewRequest(http.MethodPost, path,
			strings.NewReader("username=ghost"))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.AddCookie(&http.Cookie{Name: SessionCookie, Value: sess.Token})
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		if w.Code != http.StatusNotFound {
			t.Errorf("%s on missing entry: status %d, want 404", path, w.Code)
		}
	}
}

// TestAdminPasskeyRejectSelfBlocked verifies an operator cannot reject a
// pending second-device registration filed under their own username — both
// the per-row button is hidden and the server enforces it.
func TestAdminPasskeyRejectSelfBlocked(t *testing.T) {
	s, _ := newTestServer(t)
	// Approve "alice" first (otherwise SavePending refuses the duplicate).
	// We can't do both, so we test the server guard directly by signing in as
	// "bob" and trying to reject a pending "bob".
	seedPending(t, s, "bob")

	sess, err := s.cfg.Store.NewSession("bob", time.Hour, s.now())
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/admin/passkeys/reject",
		strings.NewReader("username=bob"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(&http.Cookie{Name: SessionCookie, Value: sess.Token})
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("self-reject status %d, want 400", w.Code)
	}
	if _, ok, _ := s.cfg.Store.GetPending("bob"); !ok {
		t.Fatal("self-reject must not delete the pending entry")
	}
}

// TestAdminPasskeyValidatesUsername verifies obviously malformed usernames
// (e.g. with a slash) are rejected before they reach the store.
func TestAdminPasskeyValidatesUsername(t *testing.T) {
	s, _ := newTestServer(t)
	sess, err := s.cfg.Store.NewSession("alice", time.Hour, s.now())
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/admin/passkeys/approve",
		strings.NewReader("username=../etc/passwd"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(&http.Cookie{Name: SessionCookie, Value: sess.Token})
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400", w.Code)
	}
}

// TestDashboardShowsPendingAlert verifies the dashboard surfaces a callout
// and the navbar shows a badge when pending registrations exist.
func TestDashboardShowsPendingAlert(t *testing.T) {
	s, _ := newTestServer(t)
	seedPending(t, s, "bob")
	seedPending(t, s, "carol")

	sess, err := s.cfg.Store.NewSession("alice", time.Hour, s.now())
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookie, Value: sess.Token})
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d", w.Code)
	}
	body := w.Body.String()
	for _, want := range []string{
		"2 passkey registration(s) awaiting approval",
		`href="/admin/passkeys"`,
		`title="2 pending registration(s) awaiting approval"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("dashboard missing %q; body:\n%s", want, body)
		}
	}
}

// TestRegisterPageMentionsUIApproval verifies the register page documents the
// UI approval path alongside the CLI one.
func TestRegisterPageMentionsUIApproval(t *testing.T) {
	s, _ := newTestServer(t)
	req := httptest.NewRequest(http.MethodGet, "/register", nil)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d", w.Code)
	}
	body := w.Body.String()
	for _, want := range []string{
		"Passkeys</a> admin page",
		"agentloop passkey approve",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("register page missing %q; body:\n%s", want, body)
		}
	}
}

// TestIssueTailRequiresAuth verifies the new SSE endpoint is gated behind a
// session cookie like every other UI route. The browser EventSource will fail
// the connection on the redirect, which is the right behaviour — anonymous
// tailing of an issue would leak prompt text and tool inputs.
func TestIssueTailRequiresAuth(t *testing.T) {
	s, _ := newTestServer(t)
	req := httptest.NewRequest(http.MethodGet, "/loop/demo/issue/42/tail", nil)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusSeeOther {
		t.Fatalf("status %d, want 303", w.Code)
	}
	if loc := w.Header().Get("Location"); loc != "/login" {
		t.Fatalf("Location = %q, want /login", loc)
	}
}

// TestIssueTailIdleWhenNoLock seeds an issue meta directory whose lock file
// is absent; the handler must reply with a single SSE "idle" frame so the
// client knows there's nothing to tail and stops reconnecting.
func TestIssueTailIdleWhenNoLock(t *testing.T) {
	s, _ := newTestServer(t)
	runStart := s.now().Add(-5 * time.Minute)
	dataDir := s.cfg.Data.DataDir
	writeIssue(t, dataDir, "demo", 42, issueFixture{
		prompt:    "plan",
		runStart:  runStart,
		runOutput: `{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn"}}` + "\n",
	})

	sess, err := s.cfg.Store.NewSession("alice", time.Hour, s.now())
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/loop/demo/issue/42/tail", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookie, Value: sess.Token})
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); ct != "text/event-stream" {
		t.Errorf("Content-Type = %q, want text/event-stream", ct)
	}
	body := w.Body.String()
	if !strings.Contains(body, "event: idle") {
		t.Errorf("body missing idle event:\n%s", body)
	}
}

// TestIssueTailStreamsAndEndsOnResult seeds an issue with a live lock and a
// complete output.json, then verifies the SSE response carries the parsed
// events in order and finishes with end/reason=success.
func TestIssueTailStreamsAndEndsOnResult(t *testing.T) {
	s, _ := newTestServer(t)
	runStart := s.now().Add(-2 * time.Minute)
	dataDir := s.cfg.Data.DataDir
	stream := strings.Join([]string{
		`{"method":"session/update","params":{"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"hi"}}}}`,
		`{"method":"session/update","params":{"update":{"sessionUpdate":"tool_call","title":"Bash","_meta":{"claudeCode":{"toolName":"Bash"}}}}}`,
		`{"id":3,"result":{"stopReason":"end_turn","usage":{"inputTokens":1,"outputTokens":2}}}`,
		``,
	}, "\n")
	writeIssue(t, dataDir, "demo", 42, issueFixture{
		prompt:    "plan",
		runStart:  runStart,
		runOutput: stream,
		lock:      liveLockInfo(t),
	})

	sess, err := s.cfg.Store.NewSession("alice", time.Hour, s.now())
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/loop/demo/issue/42/tail", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookie, Value: sess.Token})
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d", w.Code)
	}
	body := w.Body.String()
	for _, want := range []string{
		"event: chunk",
		`"text":"hi"`,
		"event: tool",
		`"name":"Bash"`,
		"event: result",
		`"stopReason":"end_turn"`,
		"event: end",
		`"reason":"success"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("tail body missing %q\nfull body:\n%s", want, body)
		}
	}
}

// TestIssuePageRendersLiveTailSection seeds a live-lock issue and asserts the
// per-issue page renders the live-tail section with the SSE URL the client
// will subscribe to. This guards the template branch behind
// {{.Detail.LockLive}}.
func TestIssuePageRendersLiveTailSection(t *testing.T) {
	s, _ := newTestServer(t)
	runStart := s.now().Add(-2 * time.Minute)
	dataDir := s.cfg.Data.DataDir
	writeIssue(t, dataDir, "demo", 42, issueFixture{
		prompt:   "plan",
		runStart: runStart,
		lock:     liveLockInfo(t),
	})

	sess, err := s.cfg.Store.NewSession("alice", time.Hour, s.now())
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/loop/demo/issue/42", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookie, Value: sess.Token})
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d", w.Code)
	}
	body := w.Body.String()
	for _, want := range []string{
		`id="live-tail"`,
		`id="tail-output"`,
		`id="tail-pause"`,
		`id="tail-scroll"`,
		`data-tail-url="/loop/demo/issue/42/tail"`,
		"Live tail",
		"new EventSource",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("issue page missing %q\nfull body:\n%s", want, body)
		}
	}
}

// TestIssuePageOmitsLiveTailWhenLockStale verifies the live-tail section is
// suppressed when the lock is not live. Otherwise an EventSource would open
// on every page load, the server would say "idle", and the user would briefly
// see an empty pane that promises a stream that never arrives.
func TestIssuePageOmitsLiveTailWhenLockStale(t *testing.T) {
	s, _ := newTestServer(t)
	runStart := s.now().Add(-2 * time.Minute)
	dataDir := s.cfg.Data.DataDir
	writeIssue(t, dataDir, "demo", 42, issueFixture{
		prompt:    "plan",
		runStart:  runStart,
		runOutput: `{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn"}}` + "\n",
		lock:      &lock.Info{PID: 1, Match: "nope"},
	})

	sess, err := s.cfg.Store.NewSession("alice", time.Hour, s.now())
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/loop/demo/issue/42", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookie, Value: sess.Token})
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d", w.Code)
	}
	body := w.Body.String()
	for _, unwanted := range []string{`id="live-tail"`, `id="tail-output"`, "new EventSource"} {
		if strings.Contains(body, unwanted) {
			t.Errorf("stale-lock issue page must not contain %q\nfull body:\n%s", unwanted, body)
		}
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

// newTestServerWithMetrics builds a test server with a registry pre-seeded
// with one tick so the /metrics endpoint and the dashboard Loop-health card
// have content to render.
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

// TestDashboardShowsLoopHealthPanel — wiring a registry exposes a per-loop
// health row on the dashboard.
func TestDashboardShowsLoopHealthPanel(t *testing.T) {
	s, reg := newTestServerWithMetrics(t)
	reg.RecordTick("demo", metrics.Snapshot{
		Started:      4,
		FinishedOK:   3,
		FinishedFail: 1,
		Merged:       2,
	}, 500*time.Millisecond, s.now().Add(-time.Minute), nil)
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
		"Loop health",
		`href="/metrics"`,
		`href="/loop/demo"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("dashboard missing %q in body", want)
		}
	}
}

// TestDashboardHidesHealthPanelWithoutMetrics — without a registry the panel
// is not rendered, so a `serve` instance without metrics looks the same as
// before this change.
func TestDashboardHidesHealthPanelWithoutMetrics(t *testing.T) {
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
	if strings.Contains(w.Body.String(), "Loop health") {
		t.Errorf("dashboard unexpectedly contains Loop health panel without metrics wired")
	}
}
