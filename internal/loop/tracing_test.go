package loop

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/lock"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// installSpanRecorder swaps in an in-memory tracer provider so a test can read
// the span attributes finishOne emits (issue #1179), restoring the previous
// global provider on cleanup.
func installSpanRecorder(t *testing.T) *tracetest.SpanRecorder {
	t.Helper()
	sr := tracetest.NewSpanRecorder()
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr)))
	t.Cleanup(func() { otel.SetTracerProvider(prev) })
	return sr
}

// runFinishSpanAttrs returns the attributes of the single "run.finish" span
// whose run.branch equals branch, failing if there is not exactly one. A tick
// can finish several runs (a relabel re-dispatches within the same tick), so
// selecting by branch is what isolates the decision under test.
func runFinishSpanAttrs(t *testing.T, sr *tracetest.SpanRecorder, branch string) map[attribute.Key]attribute.Value {
	t.Helper()
	var attrs map[attribute.Key]attribute.Value
	found := 0
	for _, s := range sr.Ended() {
		if s.Name() != "run.finish" {
			continue
		}
		m := map[attribute.Key]attribute.Value{}
		for _, kv := range s.Attributes() {
			m[kv.Key] = kv.Value
		}
		if m[attribute.Key("run.branch")].AsString() != branch {
			continue
		}
		found++
		attrs = m
	}
	if found != 1 {
		t.Fatalf("expected exactly one run.finish span with branch=%q, got %d", branch, found)
	}
	return attrs
}

// TestFinishOneAuthSkipSpanAttributes asserts that when an auth failure is
// suppressed because .credentials.json was replaced mid-run (issue #1162), the
// run.finish span records the decision (issue #1179): branch=auth,
// isAuthError=true, hold NOT armed, and the credentials-modified skip reason —
// plus a credential-health snapshot for the fresh, unexpired token.
func TestFinishOneAuthSkipSpanAttributes(t *testing.T) {
	sr := installSpanRecorder(t)

	origHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", origHome) }()
	tmp := t.TempDir()
	_ = os.Setenv("HOME", tmp)

	claudeDir := filepath.Join(tmp, ".claude")
	if err := os.MkdirAll(claudeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	credFile := filepath.Join(claudeDir, ".credentials.json")

	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	bin := stub(t, "")
	r := newRunner(t, f, bin)

	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "node"}); err != nil {
		t.Fatal(err)
	}
	runStart := now().Add(-5 * time.Minute)
	runDir, err := r.store(1).CreateRun(runStart)
	if err != nil {
		t.Fatal(err)
	}
	out := `{"jsonrpc":"2.0","id":"1","error":{"code":-32603,"message":"Internal error: Failed to authenticate: OAuth session expired and could not be refreshed"}}` + "\n"
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}

	// Operator reconnected mid-run: fresh, unexpired token whose mtime is after
	// the run started.
	expiresAt := now().Add(4 * time.Hour).UnixMilli()
	newCreds := `{"claudeAiOauth":{"accessToken":"fresh-token","expiresAt":` + strconv.FormatInt(expiresAt, 10) + `}}`
	if err := os.WriteFile(credFile, []byte(newCreds), 0o644); err != nil {
		t.Fatal(err)
	}
	newMtime := runStart.Add(2 * time.Minute)
	if err := os.Chtimes(credFile, newMtime, newMtime); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	attrs := runFinishSpanAttrs(t, sr, "auth")
	assertStr(t, attrs, "run.errorKind", "other")
	assertBool(t, attrs, "auth.isAuthError", true)
	assertBool(t, attrs, "auth.hold.armed", false)
	assertStr(t, attrs, "auth.hold.skipReason", "credentials-modified-after-start")
	assertBool(t, attrs, "claude.connected", true)
	assertBool(t, attrs, "claude.expired", false)
	if got := attrs["claude.expiresAtRaw"].AsInt64(); got != expiresAt {
		t.Errorf("claude.expiresAtRaw = %d, want %d", got, expiresAt)
	}
}

// TestFinishOneSuccessSpanBranch asserts the happy path tags the span
// branch=success with no errorKind (issue #1179).
func TestFinishOneSuccessSpanBranch(t *testing.T) {
	sr := installSpanRecorder(t)

	origHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", origHome) }()
	_ = os.Setenv("HOME", t.TempDir())

	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	bin := stub(t, `
cat <<'EOF'
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"<!-- loop-plan -->\nplan\n<!-- /loop-plan -->"}}}}
{"jsonrpc":"2.0","id":"1","result":{"stopReason":"end_turn"}}
EOF
`)
	r := newRunner(t, f, bin)

	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "node"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.store(1).CreateRun(now().Add(-1 * time.Minute)); err != nil {
		t.Fatal(err)
	}
	runDir, _, err := r.store(1).LatestRunDir()
	if err != nil {
		t.Fatal(err)
	}
	out := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"<!-- loop-plan -->\nplan\n<!-- /loop-plan -->"}}}}
{"jsonrpc":"2.0","id":"1","result":{"stopReason":"end_turn"}}
`
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	attrs := runFinishSpanAttrs(t, sr, "success")
	if v, ok := attrs["run.errorKind"]; ok {
		t.Errorf("run.errorKind must be unset on success, got %q", v.AsString())
	}
}

func assertStr(t *testing.T, attrs map[attribute.Key]attribute.Value, key, want string) {
	t.Helper()
	if got := attrs[attribute.Key(key)].AsString(); got != want {
		t.Errorf("%s = %q, want %q", key, got, want)
	}
}

func assertBool(t *testing.T, attrs map[attribute.Key]attribute.Value, key string, want bool) {
	t.Helper()
	if got := attrs[attribute.Key(key)].AsBool(); got != want {
		t.Errorf("%s = %v, want %v", key, got, want)
	}
}
