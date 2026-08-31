package webui

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/webui/store"
	"github.com/guettli/otelhouseview/otelstore"
)

func newOTelTestServer(t *testing.T) (*Server, *otelstore.MemoryStore) {
	t.Helper()
	loopDir := t.TempDir()
	storeDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(loopDir, "demo", "prompts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(loopDir, "demo", "config.yaml"),
		[]byte("repoURL: https://example.com/x/y\nusernames: [alice]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mem := otelstore.NewMemoryStore()
	s, err := New(Config{
		RPID:      "localhost",
		Origins:   []string{"http://localhost"},
		Data:      NewData(storeFromDir(t, loopDir), t.TempDir()),
		Store:     store.New(storeDir),
		OTelStore: mem,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s, mem
}

// ciAuth gives a request a valid session cookie. The /ci/... routes are
// session-guarded (issue #1066), so the render tests below must authenticate to
// reach the handler at all.
func ciAuth(t *testing.T, s *Server, r *http.Request) {
	t.Helper()
	sess, err := s.cfg.Store.NewSession("alice", time.Hour, s.now())
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	r.AddCookie(&http.Cookie{Name: SessionCookie, Value: sess.Token})
}

// TestNilOTelStoreReturns503 pins the soft-dependency behaviour from issue #1036:
// when ClickHouse is unreachable at startup, constructing a Server with a nil
// OTelStore succeeds and the /ci/ endpoints return 503 Service Unavailable.
func TestNilOTelStoreReturns503(t *testing.T) {
	loopDir := t.TempDir()
	storeDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(loopDir, "demo", "prompts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(loopDir, "demo", "config.yaml"),
		[]byte("repoURL: https://example.com/x/y\nusernames: [alice]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := New(Config{
		RPID:      "localhost",
		Origins:   []string{"http://localhost"},
		Data:      NewData(storeFromDir(t, loopDir), t.TempDir()),
		Store:     store.New(storeDir),
		OTelStore: nil,
	})
	if err != nil {
		t.Fatalf("want nil OTelStore to be accepted, got error: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/ci/", nil)
	rec := httptest.NewRecorder()
	s.handleCIIndex(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("handleCIIndex with nil OTelStore = %d, want 503", rec.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/ci/abc123trace", nil)
	rec = httptest.NewRecorder()
	s.handleCITrace(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("handleCITrace with nil OTelStore = %d, want 503", rec.Code)
	}
}

// TestOTLPEndpointsRemoved pins that the daemon no longer accepts OTLP itself:
// /v1/traces and /v1/logs must 404 regardless of CI viewer wiring. Ingestion
// belongs to the multi-tenant otelhouse gateway now; agentloop only exports.
func TestOTLPEndpointsRemoved(t *testing.T) {
	s, _ := newOTelTestServer(t)
	for _, path := range []string{"/v1/traces", "/v1/logs"} {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(""))
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		if w.Code != http.StatusNotFound {
			t.Errorf("POST %s status %d, want 404 (receiver removed)", path, w.Code)
		}
	}
}

func TestCIIndexRendersStoredTraces(t *testing.T) {
	s, mem := newOTelTestServer(t)
	t0 := time.Now().Add(-time.Hour)
	if err := mem.WriteSpans(context.Background(), []otelstore.Span{{
		TraceID:            "abc",
		SpanID:             "root",
		Name:               "build",
		ServiceName:        "dagger",
		StartTime:          t0,
		EndTime:            t0.Add(time.Second),
		StatusCode:         1,
		ResourceAttributes: map[string]string{"ci.commit": "deadbeef"},
	}}); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/ci/", nil)
	ciAuth(t, s, req)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d", w.Code)
	}
	if !strings.Contains(w.Body.String(), "abc") {
		t.Errorf("trace id not in index: %s", w.Body.String())
	}
}

// The /ci/... viewer renders private-repo CI metadata and per-span log records,
// so it rides the same session guard as /explore (issue #1066). A logged-out
// browser navigation lands on the login page; a logged-out fetch gets a 401.
func TestCIRequiresSession(t *testing.T) {
	s, _ := newOTelTestServer(t)

	for _, path := range []string{"/ci/", "/ci/abc"} {
		nav := httptest.NewRequest(http.MethodGet, path, nil)
		nav.Header.Set("Accept", "text/html,application/xhtml+xml")
		nw := httptest.NewRecorder()
		s.ServeHTTP(nw, nav)
		if nw.Code != http.StatusSeeOther {
			t.Errorf("GET %s (browser) status %d, want 303 to login", path, nw.Code)
		}
		if got := nw.Header().Get("Location"); got != "/" {
			t.Errorf("GET %s Location = %q, want %q", path, got, "/")
		}

		fetch := httptest.NewRequest(http.MethodGet, path, nil)
		fw := httptest.NewRecorder()
		s.ServeHTTP(fw, fetch)
		if fw.Code != http.StatusUnauthorized {
			t.Errorf("GET %s (fetch) status %d, want 401", path, fw.Code)
		}
	}
}

// The index is a CI viewer, not a trace dump. The daemon shares this tenant
// and emits a span per forge API call; before the filter those drowned every
// CI run out of a 200-row listing.
func TestCIIndexListsOnlyCIRuns(t *testing.T) {
	s, mem := newOTelTestServer(t)
	t0 := time.Now().Add(-time.Hour)
	if err := mem.WriteSpans(context.Background(), []otelstore.Span{{
		// A CI run: Dagger stamps dagger.io/git.ref even when the workflow
		// sets no ci.* of its own.
		TraceID:            "cirun",
		SpanID:             "r1",
		Name:               "check",
		ServiceName:        "dagger-cli",
		StartTime:          t0,
		EndTime:            t0.Add(time.Minute),
		ResourceAttributes: map[string]string{"dagger.io/git.ref": "cafebabe"},
	}, {
		// The daemon's own trace.
		TraceID:            "daemontick",
		SpanID:             "r2",
		Name:               "tick",
		ServiceName:        "agentloop",
		StartTime:          t0.Add(time.Minute),
		EndTime:            t0.Add(2 * time.Minute),
		ResourceAttributes: map[string]string{"tenant": "agentloop"},
	}}); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/ci/", nil)
	ciAuth(t, s, req)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d", w.Code)
	}
	body := w.Body.String()
	if !strings.Contains(body, "cirun") {
		t.Errorf("CI run missing from the index: %s", body)
	}
	if strings.Contains(body, "daemontick") {
		t.Errorf("daemon trace listed on the CI index: %s", body)
	}
}

// A run older than the scan window is not listed. Without the bound the query
// scans the whole retention window on every request.
func TestCIIndexDropsRunsOutsideTheWindow(t *testing.T) {
	s, mem := newOTelTestServer(t)
	old := time.Now().Add(-ciIndexWindow - 24*time.Hour)
	if err := mem.WriteSpans(context.Background(), []otelstore.Span{{
		TraceID:            "ancient",
		SpanID:             "r1",
		Name:               "check",
		StartTime:          old,
		EndTime:            old.Add(time.Minute),
		ResourceAttributes: map[string]string{"ci.commit": "deadbeef"},
	}}); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/ci/", nil)
	ciAuth(t, s, req)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if strings.Contains(w.Body.String(), "ancient") {
		t.Errorf("run older than the window was listed")
	}
}

// blockingOTelStore models a ClickHouse that never answers: every read blocks
// until the caller's context deadline fires, then returns that error. It lets
// the timeout tests below assert the handler fails fast rather than hanging.
type blockingOTelStore struct{}

func (blockingOTelStore) GetTrace(ctx context.Context, _ string) (otelstore.Trace, error) {
	<-ctx.Done()
	return otelstore.Trace{}, ctx.Err()
}

func (blockingOTelStore) ListTraces(ctx context.Context, _ int) ([]otelstore.TraceSummary, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func (blockingOTelStore) ListTracesFiltered(ctx context.Context, _ otelstore.ListOptions) ([]otelstore.TraceSummary, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func (blockingOTelStore) Close() error { return nil }

// TestCIHandlersTimeOut pins issue #1018: a slow/unreachable ClickHouse trips
// the per-request deadline and the /ci/... handlers return 504 promptly instead
// of stalling the response thread on a store call that never returns.
func TestCIHandlersTimeOut(t *testing.T) {
	restore := clickHouseQueryTimeout
	clickHouseQueryTimeout = 20 * time.Millisecond
	t.Cleanup(func() { clickHouseQueryTimeout = restore })

	s, _ := newOTelTestServer(t)
	s.cfg.OTelStore = blockingOTelStore{}

	idx := httptest.NewRequest(http.MethodGet, "/ci/", nil)
	iw := httptest.NewRecorder()
	s.handleCIIndex(iw, idx)
	if iw.Code != http.StatusGatewayTimeout {
		t.Errorf("handleCIIndex on a hung store = %d, want 504", iw.Code)
	}

	tr := httptest.NewRequest(http.MethodGet, "/ci/abc", nil)
	tr.SetPathValue("traceID", "abc")
	tw := httptest.NewRecorder()
	s.handleCITrace(tw, tr)
	if tw.Code != http.StatusGatewayTimeout {
		t.Errorf("handleCITrace on a hung store = %d, want 504", tw.Code)
	}
}

func TestCITracePage(t *testing.T) {
	s, mem := newOTelTestServer(t)
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	if err := mem.WriteSpans(context.Background(), []otelstore.Span{{
		TraceID:   "abc",
		SpanID:    "root",
		Name:      "build",
		StartTime: t0,
		EndTime:   t0.Add(time.Second),
	}}); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/ci/abc", nil)
	ciAuth(t, s, req)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d", w.Code)
	}
	if !strings.Contains(w.Body.String(), "build") {
		t.Errorf("page does not contain span name")
	}

	miss := httptest.NewRequest(http.MethodGet, "/ci/nope", nil)
	ciAuth(t, s, miss)
	mw := httptest.NewRecorder()
	s.ServeHTTP(mw, miss)
	if mw.Code != http.StatusNotFound {
		t.Errorf("missing trace status %d, want 404", mw.Code)
	}
}
