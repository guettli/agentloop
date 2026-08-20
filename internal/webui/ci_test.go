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

// TestNewRequiresOTelStore pins the fail-hard invariant from issue #646:
// agentloop depends on the otelhouse ClickHouse infra with no fallback, so
// constructing a Server without an OTelStore must be a hard configuration
// error rather than a silently-disabled CI viewer.
func TestNewRequiresOTelStore(t *testing.T) {
	loopDir := t.TempDir()
	storeDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(loopDir, "demo", "prompts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(loopDir, "demo", "config.yaml"),
		[]byte("repoURL: https://example.com/x/y\nusernames: [alice]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := New(Config{
		RPID:    "localhost",
		Origins: []string{"http://localhost"},
		Data:    NewData(storeFromDir(t, loopDir), t.TempDir()),
		Store:   store.New(storeDir),
	})
	if err == nil {
		t.Fatal("want error when OTelStore is nil, got nil")
	}
	if !strings.Contains(err.Error(), "otel-store") {
		t.Errorf("error should mention otel-store, got %q", err.Error())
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
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d", w.Code)
	}
	if !strings.Contains(w.Body.String(), "abc") {
		t.Errorf("trace id not in index: %s", w.Body.String())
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
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if strings.Contains(w.Body.String(), "ancient") {
		t.Errorf("run older than the window was listed")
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
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d", w.Code)
	}
	if !strings.Contains(w.Body.String(), "build") {
		t.Errorf("page does not contain span name")
	}

	miss := httptest.NewRequest(http.MethodGet, "/ci/nope", nil)
	mw := httptest.NewRecorder()
	s.ServeHTTP(mw, miss)
	if mw.Code != http.StatusNotFound {
		t.Errorf("missing trace status %d, want 404", mw.Code)
	}
}
