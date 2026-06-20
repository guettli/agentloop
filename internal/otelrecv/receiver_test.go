package otelrecv

import (
	"bytes"
	"context"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"

	"github.com/guettli/agentloop/internal/otelstore"
)

// fixedTraceID / spanIDs are deterministic so tests can assert exact rows.
var (
	fixedTraceID    = mustHex("00112233445566778899aabbccddeeff")
	fixedRootSpanID = mustHex("0011223344556677")
	fixedChildSpan  = mustHex("8899aabbccddeeff")
)

func mustHex(s string) []byte {
	b, err := hex.DecodeString(s)
	if err != nil {
		panic(err)
	}
	return b
}

func newTestRequest() *coltracepb.ExportTraceServiceRequest {
	resource := &resourcepb.Resource{
		Attributes: []*commonpb.KeyValue{
			kv("service.name", "dagger"),
		},
	}
	return &coltracepb.ExportTraceServiceRequest{
		ResourceSpans: []*tracepb.ResourceSpans{{
			Resource: resource,
			ScopeSpans: []*tracepb.ScopeSpans{{
				Spans: []*tracepb.Span{
					{
						TraceId:           fixedTraceID,
						SpanId:            fixedRootSpanID,
						Name:              "build",
						Kind:              tracepb.Span_SPAN_KIND_INTERNAL,
						StartTimeUnixNano: 1_700_000_000_000_000_000,
						EndTimeUnixNano:   1_700_000_002_000_000_000,
						Status:            &tracepb.Status{Code: tracepb.Status_STATUS_CODE_OK, Message: "ok"},
						Attributes:        []*commonpb.KeyValue{kv("step", "build")},
					},
					{
						TraceId:           fixedTraceID,
						SpanId:            fixedChildSpan,
						ParentSpanId:      fixedRootSpanID,
						Name:              "go test",
						StartTimeUnixNano: 1_700_000_000_500_000_000,
						EndTimeUnixNano:   1_700_000_001_500_000_000,
					},
				},
			}},
		}},
	}
}

func kv(key, value string) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: key, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: value}}}
}

func TestTracesProtobuf(t *testing.T) {
	store := otelstore.NewMemoryStore()
	var rootCalls []string
	recv := New(store, "secret", WithRootFinishedCallback(func(id string) { rootCalls = append(rootCalls, id) }))

	body, err := proto.Marshal(newTestRequest())
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/traces", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/x-protobuf")
	req.Header.Set("Authorization", "Bearer secret")
	w := httptest.NewRecorder()

	mux := http.NewServeMux()
	recv.Routes(mux)
	mux.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	tr, err := store.GetTrace(req.Context(), hex.EncodeToString(fixedTraceID))
	if err != nil {
		t.Fatalf("GetTrace: %v", err)
	}
	if len(tr.Spans) != 2 {
		t.Fatalf("got %d spans, want 2", len(tr.Spans))
	}
	root, ok := tr.Root()
	if !ok {
		t.Fatal("no root span")
	}
	if root.ServiceName != "dagger" {
		t.Errorf("service.name not flattened onto span: %q", root.ServiceName)
	}
	if root.Attributes["step"] != "build" {
		t.Errorf("attribute not flattened: %v", root.Attributes)
	}
	if root.StatusCode != int32(tracepb.Status_STATUS_CODE_OK) {
		t.Errorf("status code: %d", root.StatusCode)
	}
	if len(rootCalls) != 1 || rootCalls[0] != hex.EncodeToString(fixedTraceID) {
		t.Errorf("OnRootFinished calls = %v, want [trace]", rootCalls)
	}
}

func TestTracesJSON(t *testing.T) {
	store := otelstore.NewMemoryStore()
	recv := New(store, "")

	body, err := protojson.Marshal(newTestRequest())
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/traces", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	mux := http.NewServeMux()
	recv.Routes(mux)
	mux.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	if got := w.Header().Get("Content-Type"); !strings.HasPrefix(got, "application/json") {
		t.Errorf("response content-type = %q, want application/json", got)
	}
	if _, err := store.GetTrace(req.Context(), hex.EncodeToString(fixedTraceID)); err != nil {
		t.Fatalf("trace not stored: %v", err)
	}
}

func TestTracesRequiresBearer(t *testing.T) {
	store := otelstore.NewMemoryStore()
	recv := New(store, "secret")

	cases := []struct {
		name string
		auth string
		want int
	}{
		{"missing", "", http.StatusUnauthorized},
		{"wrong", "Bearer nope", http.StatusUnauthorized},
		{"correct", "Bearer secret", http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body, _ := proto.Marshal(newTestRequest())
			req := httptest.NewRequest(http.MethodPost, "/v1/traces", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/x-protobuf")
			if tc.auth != "" {
				req.Header.Set("Authorization", tc.auth)
			}
			w := httptest.NewRecorder()
			mux := http.NewServeMux()
			recv.Routes(mux)
			mux.ServeHTTP(w, req)
			if w.Code != tc.want {
				t.Errorf("status %d, want %d (body=%s)", w.Code, tc.want, w.Body.String())
			}
		})
	}
}

func TestLogs(t *testing.T) {
	store := otelstore.NewMemoryStore()
	recv := New(store, "")
	mux := http.NewServeMux()
	recv.Routes(mux)

	logReq := &collogspb.ExportLogsServiceRequest{
		ResourceLogs: []*logspb.ResourceLogs{{
			Resource: &resourcepb.Resource{
				Attributes: []*commonpb.KeyValue{kv("service.name", "dagger")},
			},
			ScopeLogs: []*logspb.ScopeLogs{{
				LogRecords: []*logspb.LogRecord{{
					TimeUnixNano:   1_700_000_001_000_000_000,
					SeverityNumber: logspb.SeverityNumber_SEVERITY_NUMBER_INFO,
					SeverityText:   "INFO",
					TraceId:        fixedTraceID,
					SpanId:         fixedChildSpan,
					Body:           &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "running tests"}},
				}},
			}},
		}},
	}
	body, err := proto.Marshal(logReq)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/logs", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/x-protobuf")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	// Persist a root span so GetTrace doesn't return ErrNotFound.
	if err := store.WriteSpans(req.Context(), []otelstore.Span{{
		TraceID: hex.EncodeToString(fixedTraceID),
		SpanID:  hex.EncodeToString(fixedRootSpanID),
		Name:    "build",
	}}); err != nil {
		t.Fatal(err)
	}
	tr, err := store.GetTrace(req.Context(), hex.EncodeToString(fixedTraceID))
	if err != nil {
		t.Fatal(err)
	}
	if len(tr.Logs) != 1 {
		t.Fatalf("got %d logs, want 1", len(tr.Logs))
	}
	if tr.Logs[0].Body != "running tests" {
		t.Errorf("log body = %q", tr.Logs[0].Body)
	}
	if tr.Logs[0].ServiceName != "dagger" {
		t.Errorf("service.name = %q", tr.Logs[0].ServiceName)
	}
}

func TestTracesBadJSON(t *testing.T) {
	store := otelstore.NewMemoryStore()
	recv := New(store, "")
	mux := http.NewServeMux()
	recv.Routes(mux)

	req := httptest.NewRequest(http.MethodPost, "/v1/traces", strings.NewReader("not json"))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Errorf("status %d, want 400", w.Code)
	}
}

func TestTracesRejectsUnknownContentType(t *testing.T) {
	store := otelstore.NewMemoryStore()
	recv := New(store, "")
	mux := http.NewServeMux()
	recv.Routes(mux)

	req := httptest.NewRequest(http.MethodPost, "/v1/traces", strings.NewReader("x"))
	req.Header.Set("Content-Type", "text/plain")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Errorf("status %d, want 400 (body=%s)", w.Code, w.Body.String())
	}
}

// TestRedactsEnvSecretsFromTracesAndLogs proves that values pulled from an
// env var whose key looks sensitive (AGENTLOOP_TEST_SECRET → ..._KEY name
// pattern would match, but we use ..._SECRET here directly), plus the
// hardcoded CI dummy value, are stripped before they reach the store.
//
// The test sends a span whose Name / StatusMessage / Attributes embed the
// secret, and a log whose Body / Attributes embed it, and asserts every field
// comes back as [REDACTED].
func TestRedactsEnvSecretsFromTracesAndLogs(t *testing.T) {
	const envSecret = "supersecretval"
	t.Setenv("AGENTLOOP_TEST_SECRET", envSecret)

	store := otelstore.NewMemoryStore()
	recv := New(store, "")
	mux := http.NewServeMux()
	recv.Routes(mux)

	// Both secrets appear in the same string so we can confirm both get
	// rewritten in one pass.
	inline := func(label string) string {
		return label + " env=" + envSecret + " dummy=" + dummySecret
	}

	traceReq := &coltracepb.ExportTraceServiceRequest{
		ResourceSpans: []*tracepb.ResourceSpans{{
			Resource: &resourcepb.Resource{
				Attributes: []*commonpb.KeyValue{
					kv("service.name", "dagger"),
					kv("deployment.env", inline("prod")),
				},
			},
			ScopeSpans: []*tracepb.ScopeSpans{{
				Spans: []*tracepb.Span{{
					TraceId:           fixedTraceID,
					SpanId:            fixedRootSpanID,
					Name:              inline("step"),
					Kind:              tracepb.Span_SPAN_KIND_INTERNAL,
					StartTimeUnixNano: 1_700_000_000_000_000_000,
					EndTimeUnixNano:   1_700_000_002_000_000_000,
					Status: &tracepb.Status{
						Code:    tracepb.Status_STATUS_CODE_ERROR,
						Message: inline("status"),
					},
					Attributes: []*commonpb.KeyValue{kv("cmd", inline("bash"))},
				}},
			}},
		}},
	}
	postOTLP(t, mux, "/v1/traces", traceReq)

	logReq := &collogspb.ExportLogsServiceRequest{
		ResourceLogs: []*logspb.ResourceLogs{{
			Resource: &resourcepb.Resource{
				Attributes: []*commonpb.KeyValue{
					kv("service.name", "dagger"),
					kv("deployment.env", inline("prod")),
				},
			},
			ScopeLogs: []*logspb.ScopeLogs{{
				LogRecords: []*logspb.LogRecord{{
					TimeUnixNano: 1_700_000_001_000_000_000,
					TraceId:      fixedTraceID,
					SpanId:       fixedRootSpanID,
					Body: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{
						StringValue: inline("log"),
					}},
					Attributes: []*commonpb.KeyValue{kv("argv", inline("echo"))},
				}},
			}},
		}},
	}
	postOTLP(t, mux, "/v1/logs", logReq)

	tr, err := store.GetTrace(context.Background(), hex.EncodeToString(fixedTraceID))
	if err != nil {
		t.Fatalf("GetTrace: %v", err)
	}
	if len(tr.Spans) != 1 {
		t.Fatalf("got %d spans, want 1", len(tr.Spans))
	}
	if len(tr.Logs) != 1 {
		t.Fatalf("got %d logs, want 1", len(tr.Logs))
	}

	checks := []struct {
		field string
		got   string
	}{
		{"span.Name", tr.Spans[0].Name},
		{"span.StatusMessage", tr.Spans[0].StatusMessage},
		{"span.Attributes[cmd]", tr.Spans[0].Attributes["cmd"]},
		{"span.ResourceAttributes[deployment.env]", tr.Spans[0].ResourceAttributes["deployment.env"]},
		{"log.Body", tr.Logs[0].Body},
		{"log.Attributes[argv]", tr.Logs[0].Attributes["argv"]},
		{"log.ResourceAttributes[deployment.env]", tr.Logs[0].ResourceAttributes["deployment.env"]},
	}
	for _, c := range checks {
		if strings.Contains(c.got, envSecret) {
			t.Errorf("%s leaked env secret: %q", c.field, c.got)
		}
		if strings.Contains(c.got, dummySecret) {
			t.Errorf("%s leaked dummy secret: %q", c.field, c.got)
		}
		if !strings.Contains(c.got, "[REDACTED]") {
			t.Errorf("%s missing [REDACTED] marker: %q", c.field, c.got)
		}
	}
}

func postOTLP(t *testing.T, mux *http.ServeMux, path string, msg proto.Message) {
	t.Helper()
	body, err := proto.Marshal(msg)
	if err != nil {
		t.Fatalf("marshal %s: %v", path, err)
	}
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/x-protobuf")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("POST %s: status %d: %s", path, w.Code, w.Body.String())
	}
}

// Sanity: io.ReadAll on response body works (no chunked encoding surprises).
func TestResponseBodyIsReadable(t *testing.T) {
	store := otelstore.NewMemoryStore()
	recv := New(store, "")
	mux := http.NewServeMux()
	recv.Routes(mux)
	body, _ := proto.Marshal(newTestRequest())
	req := httptest.NewRequest(http.MethodPost, "/v1/traces", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/x-protobuf")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if _, err := io.ReadAll(w.Result().Body); err != nil {
		t.Errorf("ReadAll: %v", err)
	}
}
