// Package otelrecv is the OTLP/HTTP receiver embedded in the agentloop daemon.
//
// It exposes two endpoints on the daemon's existing HTTP server:
//
//	POST /v1/traces — ExportTraceServiceRequest
//	POST /v1/logs   — ExportLogsServiceRequest
//
// Both accept application/x-protobuf (binary OTLP, the default) and
// application/json (proto3 JSON). Every request must carry an
// Authorization: Bearer <token> header where <token> matches the value passed
// to New; mismatches return 401. The token comes from the AGENTLOOP_OTEL_TOKEN
// environment variable when the receiver is wired up in the daemon.
//
// Spans are flattened into otelstore.Span rows: resource attributes are
// denormalised onto every span so the viewer can render a single trace with a
// single SELECT. When a root span (one whose ParentSpanId is empty) finishes,
// the registered OnRootFinished callback fires — that is how the HTML viewer
// learns that a CI pipeline finished and a static page can be rendered.
package otelrecv

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"

	"github.com/guettli/agentloop/internal/otelstore"
)

// maxBodyBytes caps the request body. OTLP payloads are typically a handful of
// KB; the cap is here so a single misconfigured exporter cannot push the
// daemon to swap.
const maxBodyBytes = 8 << 20 // 8 MiB

// Receiver holds the HTTP handlers for the OTLP endpoints.
type Receiver struct {
	store          otelstore.Store
	token          string
	onRootFinished func(traceID string)
	redactor       *redactor
}

// Option configures the Receiver.
type Option func(*Receiver)

// WithRootFinishedCallback registers a callback that fires once per finished
// root span. The callback runs synchronously on the request goroutine; it
// must not block. A typical implementation enqueues the trace id for an
// async HTML render.
func WithRootFinishedCallback(fn func(traceID string)) Option {
	return func(r *Receiver) { r.onRootFinished = fn }
}

// New constructs a Receiver. token is the required Bearer credential; passing
// an empty token disables auth (intended for tests only — the daemon refuses
// to wire up the receiver without a token).
//
// The receiver snapshots the daemon environment at construction time so any
// values that look like secrets (env vars whose key contains TOKEN, SECRET,
// PASSWORD, KEY or PASS) are stripped from incoming spans / logs before they
// reach the store. See redact.go for the rules.
func New(store otelstore.Store, token string, opts ...Option) *Receiver {
	r := &Receiver{store: store, token: token, redactor: newRedactorFromEnv()}
	for _, o := range opts {
		o(r)
	}
	return r
}

// Routes registers /v1/traces and /v1/logs on mux. The receiver does not own
// the mux so it can share a listener with the existing Web UI.
func (r *Receiver) Routes(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/traces", r.handleTraces)
	mux.HandleFunc("POST /v1/logs", r.handleLogs)
}

func (r *Receiver) handleTraces(w http.ResponseWriter, req *http.Request) {
	if !r.authorize(w, req) {
		return
	}
	body, ok := readBody(w, req)
	if !ok {
		return
	}
	var msg coltracepb.ExportTraceServiceRequest
	if err := unmarshalOTLP(req.Header.Get("Content-Type"), body, &msg); err != nil {
		http.Error(w, "invalid OTLP payload: "+err.Error(), http.StatusBadRequest)
		return
	}
	spans, roots := r.flattenSpans(msg.GetResourceSpans())
	if err := r.store.WriteSpans(req.Context(), spans); err != nil {
		log.Printf("otelrecv: write spans: %v", err)
		http.Error(w, "store error", http.StatusInternalServerError)
		return
	}
	if r.onRootFinished != nil {
		for _, traceID := range roots {
			r.onRootFinished(traceID)
		}
	}
	writeOTLPAccepted(w, req)
}

func (r *Receiver) handleLogs(w http.ResponseWriter, req *http.Request) {
	if !r.authorize(w, req) {
		return
	}
	body, ok := readBody(w, req)
	if !ok {
		return
	}
	var msg collogspb.ExportLogsServiceRequest
	if err := unmarshalOTLP(req.Header.Get("Content-Type"), body, &msg); err != nil {
		http.Error(w, "invalid OTLP payload: "+err.Error(), http.StatusBadRequest)
		return
	}
	logs := r.flattenLogs(msg.GetResourceLogs())
	if err := r.store.WriteLogs(req.Context(), logs); err != nil {
		log.Printf("otelrecv: write logs: %v", err)
		http.Error(w, "store error", http.StatusInternalServerError)
		return
	}
	writeOTLPAccepted(w, req)
}

// authorize implements the bearer-token gate. An empty configured token means
// auth is disabled, which only happens in tests.
func (r *Receiver) authorize(w http.ResponseWriter, req *http.Request) bool {
	if r.token == "" {
		return true
	}
	h := req.Header.Get("Authorization")
	const prefix = "Bearer "
	if len(h) <= len(prefix) || !strings.EqualFold(h[:len(prefix)], prefix) || h[len(prefix):] != r.token {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return false
	}
	return true
}

func readBody(w http.ResponseWriter, req *http.Request) ([]byte, bool) {
	limited := http.MaxBytesReader(w, req.Body, maxBodyBytes)
	defer func() { _ = limited.Close() }()
	body, err := io.ReadAll(limited)
	if err != nil {
		http.Error(w, "read body: "+err.Error(), http.StatusBadRequest)
		return nil, false
	}
	return body, true
}

// unmarshalOTLP decodes body as either OTLP/protobuf or OTLP/JSON, picking the
// codec from Content-Type. An empty / unknown content-type defaults to
// protobuf, matching the OpenTelemetry spec.
func unmarshalOTLP(contentType string, body []byte, msg proto.Message) error {
	ct := contentType
	if i := strings.IndexByte(ct, ';'); i >= 0 {
		ct = ct[:i]
	}
	ct = strings.TrimSpace(strings.ToLower(ct))
	switch ct {
	case "application/json":
		return protojson.Unmarshal(body, msg)
	case "", "application/x-protobuf":
		return proto.Unmarshal(body, msg)
	}
	return fmt.Errorf("unsupported content type %q", contentType)
}

// writeOTLPAccepted writes the OTLP success response. The protocol expects an
// empty Export*ServiceResponse, with the response payload encoded the same way
// the request was (protobuf-by-default, JSON when the client asked for it).
func writeOTLPAccepted(w http.ResponseWriter, req *http.Request) {
	ct := req.Header.Get("Content-Type")
	if i := strings.IndexByte(ct, ';'); i >= 0 {
		ct = ct[:i]
	}
	if strings.TrimSpace(strings.ToLower(ct)) == "application/json" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("{}"))
		return
	}
	w.Header().Set("Content-Type", "application/x-protobuf")
	w.WriteHeader(http.StatusOK)
}

// flattenSpans walks the ResourceSpans tree and produces one otelstore.Span
// per OTLP Span. The second return value carries the trace ids of every root
// span seen in this batch, in insertion order — used by the receiver to
// trigger the HTML render hook.
//
// Every string-valued field is run through the receiver's redactor so secrets
// observed in the daemon environment (and the hardcoded CI dummy secret)
// never reach the store.
func (r *Receiver) flattenSpans(rsList []*tracepb.ResourceSpans) ([]otelstore.Span, []string) {
	var spans []otelstore.Span
	var roots []string
	seenRoot := make(map[string]struct{})
	for _, rs := range rsList {
		resAttrs := r.redactor.redactMap(flattenAttrs(rs.GetResource().GetAttributes()))
		serviceName := resAttrs["service.name"]
		for _, ss := range rs.GetScopeSpans() {
			for _, sp := range ss.GetSpans() {
				out := otelstore.Span{
					TraceID:            hex.EncodeToString(sp.GetTraceId()),
					SpanID:             hex.EncodeToString(sp.GetSpanId()),
					ParentSpanID:       hex.EncodeToString(sp.GetParentSpanId()),
					Name:               r.redactor.redact(sp.GetName()),
					Kind:               int32(sp.GetKind()),
					StartTime:          time.Unix(0, int64(sp.GetStartTimeUnixNano())).UTC(),
					EndTime:            time.Unix(0, int64(sp.GetEndTimeUnixNano())).UTC(),
					Attributes:         r.redactor.redactMap(flattenAttrs(sp.GetAttributes())),
					ResourceAttributes: resAttrs,
					ServiceName:        serviceName,
				}
				if st := sp.GetStatus(); st != nil {
					out.StatusCode = int32(st.GetCode())
					out.StatusMessage = r.redactor.redact(st.GetMessage())
				}
				spans = append(spans, out)
				if out.IsRoot() && out.TraceID != "" {
					if _, ok := seenRoot[out.TraceID]; !ok {
						seenRoot[out.TraceID] = struct{}{}
						roots = append(roots, out.TraceID)
					}
				}
			}
		}
	}
	return spans, roots
}

func (r *Receiver) flattenLogs(rlList []*logspb.ResourceLogs) []otelstore.LogRecord {
	var logs []otelstore.LogRecord
	for _, rl := range rlList {
		resAttrs := r.redactor.redactMap(flattenAttrs(rl.GetResource().GetAttributes()))
		serviceName := resAttrs["service.name"]
		for _, sl := range rl.GetScopeLogs() {
			for _, rec := range sl.GetLogRecords() {
				logs = append(logs, otelstore.LogRecord{
					TraceID:            hex.EncodeToString(rec.GetTraceId()),
					SpanID:             hex.EncodeToString(rec.GetSpanId()),
					Time:               time.Unix(0, int64(rec.GetTimeUnixNano())).UTC(),
					SeverityNumber:     int32(rec.GetSeverityNumber()),
					SeverityText:       rec.GetSeverityText(),
					Body:               r.redactor.redact(anyValueString(rec.GetBody())),
					Attributes:         r.redactor.redactMap(flattenAttrs(rec.GetAttributes())),
					ResourceAttributes: resAttrs,
					ServiceName:        serviceName,
				})
			}
		}
	}
	return logs
}

// flattenAttrs collapses an OTLP KeyValue list into a plain string map. AnyValue
// branches that are not naturally textual (lists, kvlists, bytes) are rendered
// via the proto-JSON encoding so nothing is silently dropped.
func flattenAttrs(kvs []*commonpb.KeyValue) map[string]string {
	if len(kvs) == 0 {
		return nil
	}
	out := make(map[string]string, len(kvs))
	for _, kv := range kvs {
		out[kv.GetKey()] = anyValueString(kv.GetValue())
	}
	return out
}

// anyValueString renders an OTLP AnyValue as a string. Scalar branches are
// returned verbatim; composite branches fall back to proto-JSON so the value
// is at least inspectable in the viewer rather than lost.
func anyValueString(v *commonpb.AnyValue) string {
	if v == nil {
		return ""
	}
	switch x := v.GetValue().(type) {
	case *commonpb.AnyValue_StringValue:
		return x.StringValue
	case *commonpb.AnyValue_BoolValue:
		if x.BoolValue {
			return "true"
		}
		return "false"
	case *commonpb.AnyValue_IntValue:
		return fmt.Sprintf("%d", x.IntValue)
	case *commonpb.AnyValue_DoubleValue:
		return fmt.Sprintf("%g", x.DoubleValue)
	case *commonpb.AnyValue_BytesValue:
		return hex.EncodeToString(x.BytesValue)
	}
	b, err := protojson.Marshal(v)
	if err != nil {
		return ""
	}
	// Round-trip through encoding/json to compact whitespace; protojson can
	// emit indented output depending on package defaults.
	var any json.RawMessage = b
	c, err := json.Marshal(any)
	if err != nil {
		return string(b)
	}
	return string(c)
}
