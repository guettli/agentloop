package webui

import (
	"bytes"
	"context"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"

	"github.com/guettli/agentloop/internal/otelstore"
	"github.com/guettli/agentloop/internal/webui/store"
)

func newOTelTestServer(t *testing.T, token string) (*Server, otelstore.Store) {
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
		Data:      NewData(loopDir, t.TempDir()),
		Store:     store.New(storeDir),
		OTelStore: mem,
		OTelToken: token,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s, mem
}

func makeTraceRequest(traceID, spanID []byte) *coltracepb.ExportTraceServiceRequest {
	return &coltracepb.ExportTraceServiceRequest{
		ResourceSpans: []*tracepb.ResourceSpans{{
			Resource: &resourcepb.Resource{
				Attributes: []*commonpb.KeyValue{{Key: "service.name", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "dagger"}}}},
			},
			ScopeSpans: []*tracepb.ScopeSpans{{
				Spans: []*tracepb.Span{{
					TraceId:           traceID,
					SpanId:            spanID,
					Name:              "build",
					StartTimeUnixNano: 1_700_000_000_000_000_000,
					EndTimeUnixNano:   1_700_000_002_000_000_000,
					Status:            &tracepb.Status{Code: tracepb.Status_STATUS_CODE_OK},
				}},
			}},
		}},
	}
}

func TestOTLPTracesIngestThroughServer(t *testing.T) {
	s, mem := newOTelTestServer(t, "tok")
	traceID := mustHexDecode(t, "00112233445566778899aabbccddeeff")
	spanID := mustHexDecode(t, "0011223344556677")
	body, err := proto.Marshal(makeTraceRequest(traceID, spanID))
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/traces", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/x-protobuf")
	req.Header.Set("Authorization", "Bearer tok")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	tr, err := mem.GetTrace(context.Background(), hex.EncodeToString(traceID))
	if err != nil {
		t.Fatalf("trace not stored: %v", err)
	}
	if tr.Spans[0].Name != "build" {
		t.Errorf("unexpected stored span: %+v", tr.Spans[0])
	}
}

func TestOTLPTracesEndpointDisabledWithoutToken(t *testing.T) {
	s, _ := newOTelTestServer(t, "")
	body, _ := proto.Marshal(makeTraceRequest(
		mustHexDecode(t, "00112233445566778899aabbccddeeff"),
		mustHexDecode(t, "0011223344556677"),
	))
	req := httptest.NewRequest(http.MethodPost, "/v1/traces", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/x-protobuf")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status %d, want 404 when receiver disabled", w.Code)
	}
}

func TestCIIndexRendersStoredTraces(t *testing.T) {
	s, mem := newOTelTestServer(t, "tok")
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	if err := mem.WriteSpans(context.Background(), []otelstore.Span{{
		TraceID:     "abc",
		SpanID:      "root",
		Name:        "build",
		ServiceName: "dagger",
		StartTime:   t0,
		EndTime:     t0.Add(time.Second),
		StatusCode:  1,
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

func TestCITracePage(t *testing.T) {
	s, mem := newOTelTestServer(t, "tok")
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

func mustHexDecode(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
