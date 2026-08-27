package webui

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/metrics"
	"github.com/guettli/agentloop/internal/webhook"
	"github.com/guettli/agentloop/internal/webui/store"
	"github.com/guettli/otelhouseview/otelstore"
)

const testWebhookSecret = "this-is-a-long-secret"

// newTestServerForWebhook returns a Server backed by a loop whose config.yaml
// declares testWebhookSecret. The boolean toggles whether an OnWebhook
// callback is wired (false simulates read-only `agentloop serve`).
func newTestServerForWebhook(t *testing.T, withCallback bool) (*Server, *atomic.Int32, string) {
	t.Helper()
	loopDir := t.TempDir()
	dataDir := t.TempDir()
	storeDir := t.TempDir()

	if err := os.MkdirAll(filepath.Join(loopDir, "demo", "prompts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(loopDir, "demo", "config.yaml"),
		[]byte("repoURL: https://github.com/guettli/agentloop\nusernames: [alice]\nwebhookSecret: "+testWebhookSecret+"\n"),
		0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(loopDir, "demo", "prompts", "plan.md"),
		[]byte("---\ninputLabel: loop/plan\ninProcessLabel: loop/plan-in-process\noutputLabel: loop/plan-done\n---\nBody.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := Config{
		RPID:      "localhost",
		Origins:   []string{"http://localhost"},
		Data:      NewData(storeFromDir(t, loopDir), dataDir),
		Store:     store.New(storeDir),
		OTelStore: otelstore.NewMemoryStore(),
	}
	calls := new(atomic.Int32)
	var lastLoop atomic.Value
	lastLoop.Store("")
	if withCallback {
		cfg.OnWebhook = func(name string) {
			calls.Add(1)
			lastLoop.Store(name)
		}
	}
	s, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	s.SetClock(func() time.Time { return time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC) })
	return s, calls, loopDir
}

func ghSig(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func TestWebhookReadOnlyServerReturns503(t *testing.T) {
	s, calls, _ := newTestServerForWebhook(t, false)
	body := []byte(`{"repository":{"full_name":"guettli/agentloop"}}`)
	r := httptest.NewRequest(http.MethodPost, "/webhooks/demo", strings.NewReader(string(body)))
	r.Header.Set("X-GitHub-Event", "issues")
	r.Header.Set("X-Hub-Signature-256", ghSig(testWebhookSecret, body))
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", w.Code)
	}
	if got := calls.Load(); got != 0 {
		t.Errorf("OnWebhook calls = %d, want 0", got)
	}
}

func TestWebhookUnknownLoop404(t *testing.T) {
	s, _, _ := newTestServerForWebhook(t, true)
	body := []byte(`{}`)
	r := httptest.NewRequest(http.MethodPost, "/webhooks/nope", strings.NewReader(string(body)))
	r.Header.Set("X-GitHub-Event", "issues")
	r.Header.Set("X-Hub-Signature-256", ghSig(testWebhookSecret, body))
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404", w.Code)
	}
}

func TestWebhookSecretUnsetReturns401(t *testing.T) {
	s, _, _ := newTestServerForWebhook(t, true)
	// Clear the webhookSecret in the config store so the handler sees no
	// effective secret and rejects the delivery. The v1 test rewrote the
	// on-disk config.yaml, but the daemon now reads from the DB (issue #687)
	// so the mutation has to hit the store instead.
	repo, err := s.cfg.Data.ConfigStore.LoadOne(context.Background(), "demo")
	if err != nil {
		t.Fatalf("LoadOne: %v", err)
	}
	repo.Config.WebhookSecret = ""
	if err := s.cfg.Data.ConfigStore.UpsertRepo(context.Background(), repo); err != nil {
		t.Fatalf("UpsertRepo: %v", err)
	}
	body := []byte(`{}`)
	r := httptest.NewRequest(http.MethodPost, "/webhooks/demo", strings.NewReader(string(body)))
	r.Header.Set("X-GitHub-Event", "issues")
	r.Header.Set("X-Hub-Signature-256", ghSig(testWebhookSecret, body))
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", w.Code)
	}
}

func TestWebhookBadSignatureReturns401(t *testing.T) {
	s, calls, _ := newTestServerForWebhook(t, true)
	body := []byte(`{"repository":{"full_name":"guettli/agentloop"}}`)
	r := httptest.NewRequest(http.MethodPost, "/webhooks/demo", strings.NewReader(string(body)))
	r.Header.Set("X-GitHub-Event", "issues")
	r.Header.Set("X-Hub-Signature-256", ghSig("wrong-secret-but-long", body))
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", w.Code)
	}
	if got := calls.Load(); got != 0 {
		t.Errorf("OnWebhook calls = %d, want 0", got)
	}
}

func TestWebhookUnknownProviderReturns400(t *testing.T) {
	s, _, _ := newTestServerForWebhook(t, true)
	body := []byte(`{}`)
	r := httptest.NewRequest(http.MethodPost, "/webhooks/demo", strings.NewReader(string(body)))
	// No X-*-Event header at all.
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", w.Code)
	}
}

func TestWebhookPingReturns200WithoutWake(t *testing.T) {
	s, calls, _ := newTestServerForWebhook(t, true)
	body := []byte(`{"zen":"non sibi sed patriae"}`)
	r := httptest.NewRequest(http.MethodPost, "/webhooks/demo", strings.NewReader(string(body)))
	r.Header.Set("X-GitHub-Event", "ping")
	r.Header.Set("X-Hub-Signature-256", ghSig(testWebhookSecret, body))
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Errorf("status = %d, want 200", w.Code)
	}
	if got := calls.Load(); got != 0 {
		t.Errorf("OnWebhook calls = %d, want 0 (ping does not wake)", got)
	}
}

// push is irrelevant here because the demo loop does not enable
// repo-triggered jobs. On a loop that does, it takes the narrow path instead —
// see TestWebhookPushWakesRepoTriggerScanWhenOptedIn (issue #1224).
func TestWebhookIrrelevantEventReturns204(t *testing.T) {
	s, calls, _ := newTestServerForWebhook(t, true)
	body := []byte(`{"repository":{"full_name":"guettli/agentloop"}}`)
	r := httptest.NewRequest(http.MethodPost, "/webhooks/demo", strings.NewReader(string(body)))
	r.Header.Set("X-GitHub-Event", "push")
	r.Header.Set("X-Hub-Signature-256", ghSig(testWebhookSecret, body))
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != http.StatusNoContent {
		t.Errorf("status = %d, want 204", w.Code)
	}
	if got := calls.Load(); got != 0 {
		t.Errorf("OnWebhook calls = %d, want 0", got)
	}
}

func TestWebhookRepoMismatchReturns400(t *testing.T) {
	s, calls, _ := newTestServerForWebhook(t, true)
	body := []byte(`{"repository":{"full_name":"someone/other"}}`)
	r := httptest.NewRequest(http.MethodPost, "/webhooks/demo", strings.NewReader(string(body)))
	r.Header.Set("X-GitHub-Event", "issues")
	r.Header.Set("X-Hub-Signature-256", ghSig(testWebhookSecret, body))
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", w.Code)
	}
	if got := calls.Load(); got != 0 {
		t.Errorf("OnWebhook calls = %d, want 0", got)
	}
}

func TestWebhookHappyPathCallsOnWebhook(t *testing.T) {
	s, calls, _ := newTestServerForWebhook(t, true)
	body := []byte(`{"repository":{"full_name":"guettli/agentloop"}}`)
	r := httptest.NewRequest(http.MethodPost, "/webhooks/demo", strings.NewReader(string(body)))
	r.Header.Set("X-GitHub-Event", "issues")
	r.Header.Set("X-Hub-Signature-256", ghSig(testWebhookSecret, body))
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != http.StatusAccepted {
		t.Errorf("status = %d, want 202", w.Code)
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("OnWebhook calls = %d, want 1", got)
	}
}

// TestWebhookMetricsInstrumented checks the receiver emits the observability
// counters: a verified delivery bumps received{loop,event}, a bad signature
// bumps rejected{reason="bad_signature"}. This is the webhook-health signal
// whose absence meant a silent delivery outage was previously invisible.
func TestWebhookMetricsInstrumented(t *testing.T) {
	s, _, _ := newTestServerForWebhook(t, true)
	reg := metrics.NewRegistry()
	s.cfg.Metrics = reg

	body := []byte(`{"repository":{"full_name":"guettli/agentloop"}}`)

	// Verified, relevant delivery -> received{event="issues"}.
	good := httptest.NewRequest(http.MethodPost, "/webhooks/demo", strings.NewReader(string(body)))
	good.Header.Set("X-GitHub-Event", "issues")
	good.Header.Set("X-Hub-Signature-256", ghSig(testWebhookSecret, body))
	s.ServeHTTP(httptest.NewRecorder(), good)

	// Wrong signature -> rejected{reason="bad_signature"}.
	bad := httptest.NewRequest(http.MethodPost, "/webhooks/demo", strings.NewReader(string(body)))
	bad.Header.Set("X-GitHub-Event", "issues")
	bad.Header.Set("X-Hub-Signature-256", ghSig("wrong-secret-but-long", body))
	s.ServeHTTP(httptest.NewRecorder(), bad)

	rec := httptest.NewRecorder()
	reg.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	out := rec.Body.String()
	for _, want := range []string{
		`agentloop_webhook_received_total{event="issues",loop="demo"} 1`,
		`agentloop_webhook_rejected_total{reason="bad_signature"} 1`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("rendered metrics missing %q\n---\n%s", want, out)
		}
	}
}

// TestWebhookCallsOnIssueOpenedForOpenedAction wires an OnIssueOpened sink
// alongside OnWebhook and verifies the webhook layer dispatches to the new
// callback whenever it sees an issues/opened delivery (#539). Other shapes
// — different action, different event, PR sub-form — must not fire it.
func TestWebhookCallsOnIssueOpenedForOpenedAction(t *testing.T) {
	s, calls, _ := newTestServerForWebhook(t, true)
	openedCalls := new(atomic.Int32)
	openedIssue := new(atomic.Int32)
	openedLoop := new(atomic.Value)
	openedLoop.Store("")
	s.cfg.OnIssueOpened = func(name string, n int) {
		openedCalls.Add(1)
		openedIssue.Store(int32(n))
		openedLoop.Store(name)
	}

	cases := []struct {
		name        string
		event       string
		body        string
		wantOpened  bool
		wantWebhook bool
		wantIssue   int32
	}{
		{
			name:        "issues/opened fires OnIssueOpened",
			event:       "issues",
			body:        `{"action":"opened","issue":{"number":142},"repository":{"full_name":"guettli/agentloop"}}`,
			wantOpened:  true,
			wantWebhook: true,
			wantIssue:   142,
		},
		{
			name:        "issues/edited does not fire",
			event:       "issues",
			body:        `{"action":"edited","issue":{"number":142},"repository":{"full_name":"guettli/agentloop"}}`,
			wantWebhook: true,
		},
		{
			name:        "issues/labeled does not fire",
			event:       "issues",
			body:        `{"action":"labeled","issue":{"number":142},"repository":{"full_name":"guettli/agentloop"}}`,
			wantWebhook: true,
		},
		{
			name:        "pull_request opened does not fire",
			event:       "pull_request",
			body:        `{"action":"opened","pull_request":{"number":3,"head":{"sha":"abc","ref":"f"}},"repository":{"full_name":"guettli/agentloop"}}`,
			wantWebhook: true,
		},
		{
			name:        "issues/opened with PR sub-form does not fire",
			event:       "issues",
			body:        `{"action":"opened","issue":{"number":7,"pull_request":{}},"repository":{"full_name":"guettli/agentloop"}}`,
			wantWebhook: true,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			before := openedCalls.Load()
			beforeWake := calls.Load()
			body := []byte(c.body)
			r := httptest.NewRequest(http.MethodPost, "/webhooks/demo", strings.NewReader(string(body)))
			r.Header.Set("X-GitHub-Event", c.event)
			r.Header.Set("X-Hub-Signature-256", ghSig(testWebhookSecret, body))
			w := httptest.NewRecorder()
			s.ServeHTTP(w, r)
			if w.Code != http.StatusAccepted {
				t.Fatalf("status = %d, want 202", w.Code)
			}
			if c.wantWebhook && calls.Load() != beforeWake+1 {
				t.Errorf("OnWebhook calls delta = %d, want 1", calls.Load()-beforeWake)
			}
			delta := openedCalls.Load() - before
			if c.wantOpened && delta != 1 {
				t.Errorf("OnIssueOpened calls delta = %d, want 1", delta)
			}
			if !c.wantOpened && delta != 0 {
				t.Errorf("OnIssueOpened calls delta = %d, want 0", delta)
			}
			if c.wantOpened {
				if got := openedIssue.Load(); got != c.wantIssue {
					t.Errorf("OnIssueOpened issue = %d, want %d", got, c.wantIssue)
				}
				if got, _ := openedLoop.Load().(string); got != "demo" {
					t.Errorf("OnIssueOpened loop = %q, want %q", got, "demo")
				}
			}
		})
	}
}

// TestWebhookCreatesStubForNewIssueWithInputLabel verifies that a verified
// "issues.opened" delivery carrying one of the loop's configured input labels
// causes the webhook layer to write a NNNN.meta/stub.json record (#552). This
// is the visibility fix the issue asks for: a freshly-opened ticket appears
// in the loop view immediately, even when the forge API is rate-limited and
// the regular ListIssuesByLabel discovery path cannot run.
func TestWebhookCreatesStubForNewIssueWithInputLabel(t *testing.T) {
	s, _, loopDir := newTestServerForWebhook(t, true)
	dataDir := s.cfg.Data.DataDir
	body := []byte(`{
		"action":"opened",
		"issue":{"number":1729,"title":"hello","labels":[{"name":"loop/plan"}]},
		"repository":{"full_name":"guettli/agentloop"}
	}`)
	r := httptest.NewRequest(http.MethodPost, "/webhooks/demo", strings.NewReader(string(body)))
	r.Header.Set("X-GitHub-Event", "issues")
	r.Header.Set("X-Hub-Signature-256", ghSig(testWebhookSecret, body))
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", w.Code)
	}
	stub := filepath.Join(dataDir, "demo", "issues", "1729.meta", "stub.json")
	if _, err := os.Stat(stub); err != nil {
		t.Fatalf("stub.json should exist after issues.opened: %v", err)
	}
	_ = loopDir
}

// TestWebhookSkipsStubWhenIssueLacksInputLabel guards against the meta dir
// filling up with unrelated activity in the repo: an issue carrying no
// configured input label is ignored (#552).
func TestWebhookSkipsStubWhenIssueLacksInputLabel(t *testing.T) {
	s, _, _ := newTestServerForWebhook(t, true)
	dataDir := s.cfg.Data.DataDir
	body := []byte(`{
		"action":"opened",
		"issue":{"number":17,"title":"unrelated","labels":[{"name":"question"}]},
		"repository":{"full_name":"guettli/agentloop"}
	}`)
	r := httptest.NewRequest(http.MethodPost, "/webhooks/demo", strings.NewReader(string(body)))
	r.Header.Set("X-GitHub-Event", "issues")
	r.Header.Set("X-Hub-Signature-256", ghSig(testWebhookSecret, body))
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", w.Code)
	}
	stub := filepath.Join(dataDir, "demo", "issues", "17.meta", "stub.json")
	if _, err := os.Stat(stub); !os.IsNotExist(err) {
		t.Fatalf("stub.json must not be created without an input label: stat err = %v", err)
	}
}

// TestWebhookStubCreatedOnLabeled covers the case the reporter ran into: an
// issue created without a label, then labelled `loop/plan`. The labeled
// delivery should trigger the stub even when the opened delivery did not.
func TestWebhookStubCreatedOnLabeled(t *testing.T) {
	s, _, _ := newTestServerForWebhook(t, true)
	dataDir := s.cfg.Data.DataDir
	body := []byte(`{
		"action":"labeled",
		"issue":{"number":42,"title":"after-label","labels":[{"name":"loop/plan"}]},
		"repository":{"full_name":"guettli/agentloop"}
	}`)
	r := httptest.NewRequest(http.MethodPost, "/webhooks/demo", strings.NewReader(string(body)))
	r.Header.Set("X-GitHub-Event", "issues")
	r.Header.Set("X-Hub-Signature-256", ghSig(testWebhookSecret, body))
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", w.Code)
	}
	stub := filepath.Join(dataDir, "demo", "issues", "42.meta", "stub.json")
	if _, err := os.Stat(stub); err != nil {
		t.Fatalf("stub.json should exist after issues.labeled: %v", err)
	}
}

func TestWebhookAcceptsEventWithoutRepoField(t *testing.T) {
	s, calls, _ := newTestServerForWebhook(t, true)
	body := []byte(`{"action":"opened"}`)
	r := httptest.NewRequest(http.MethodPost, "/webhooks/demo", strings.NewReader(string(body)))
	r.Header.Set("X-GitHub-Event", "issues")
	r.Header.Set("X-Hub-Signature-256", ghSig(testWebhookSecret, body))
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != http.StatusAccepted {
		t.Errorf("status = %d, want 202", w.Code)
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("OnWebhook calls = %d, want 1", got)
	}
}

// TestWebhookCallsOnWebhookHint wires an OnWebhookHint sink alongside
// OnWebhook and verifies the webhook layer hands the verified envelope back
// to the daemon for targeted-tick decoding (issue #556). The hint callback
// fires for every relevant delivery — the daemon decodes the body itself
// and may decline to record a hint (no issue/PR number found); the wake-up
// always fires.
func TestWebhookCallsOnWebhookHint(t *testing.T) {
	s, calls, _ := newTestServerForWebhook(t, true)
	hintCalls := new(atomic.Int32)
	hintEvent := new(atomic.Value)
	hintEvent.Store("")
	hintLoop := new(atomic.Value)
	hintLoop.Store("")
	s.cfg.OnWebhookHint = func(name string, ev webhook.Event, body []byte) {
		hintCalls.Add(1)
		hintEvent.Store(ev.Name)
		hintLoop.Store(name)
		_ = body
	}

	body := []byte(`{"action":"opened","pull_request":{"number":42,"head":{"sha":"a","ref":"b"}},"repository":{"full_name":"guettli/agentloop"}}`)
	r := httptest.NewRequest(http.MethodPost, "/webhooks/demo", strings.NewReader(string(body)))
	r.Header.Set("X-GitHub-Event", "pull_request")
	r.Header.Set("X-Hub-Signature-256", ghSig(testWebhookSecret, body))
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)

	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", w.Code)
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("OnWebhook calls = %d, want 1", got)
	}
	if got := hintCalls.Load(); got != 1 {
		t.Errorf("OnWebhookHint calls = %d, want 1", got)
	}
	if got, _ := hintEvent.Load().(string); got != "pull_request" {
		t.Errorf("OnWebhookHint event = %q, want pull_request", got)
	}
	if got, _ := hintLoop.Load().(string); got != "demo" {
		t.Errorf("OnWebhookHint loop = %q, want demo", got)
	}
}

// TestWebhookHintNotCalledOnPing covers the ping short-circuit: a test
// delivery must respond 200 without firing any of the wake/hint callbacks.
func TestWebhookHintNotCalledOnPing(t *testing.T) {
	s, calls, _ := newTestServerForWebhook(t, true)
	hintCalls := new(atomic.Int32)
	s.cfg.OnWebhookHint = func(string, webhook.Event, []byte) { hintCalls.Add(1) }

	body := []byte(`{"zen":"non sibi sed patriae"}`)
	r := httptest.NewRequest(http.MethodPost, "/webhooks/demo", strings.NewReader(string(body)))
	r.Header.Set("X-GitHub-Event", "ping")
	r.Header.Set("X-Hub-Signature-256", ghSig(testWebhookSecret, body))
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	if got := calls.Load(); got != 0 {
		t.Errorf("OnWebhook calls = %d, want 0 (ping)", got)
	}
	if got := hintCalls.Load(); got != 0 {
		t.Errorf("OnWebhookHint calls = %d, want 0 (ping)", got)
	}
}

// A verified delivery is the daemon's authoritative "the hook is wired"
// signal, so OnWebhookVerified must fire for every delivery that passes HMAC
// verification — including a ping and an event the loop does not act on, which
// prove wiring just as well as an actionable one. Issue #964.
func TestWebhookVerifiedCallbackFiresBeforeRelevanceBranches(t *testing.T) {
	for _, tc := range []struct {
		name, event string
		body        string
		wantStatus  int
	}{
		{"ping", "ping", `{"zen":"non sibi sed patriae"}`, http.StatusOK},
		{"irrelevant", "push", `{"repository":{"full_name":"guettli/agentloop"}}`, http.StatusNoContent},
		{"relevant", "issues", `{"repository":{"full_name":"guettli/agentloop"}}`, http.StatusAccepted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, _ := newTestServerForWebhook(t, true)
			verified := new(atomic.Int32)
			var gotLoop atomic.Value
			gotLoop.Store("")
			s.cfg.OnWebhookVerified = func(name string) {
				verified.Add(1)
				gotLoop.Store(name)
			}

			body := []byte(tc.body)
			r := httptest.NewRequest(http.MethodPost, "/webhooks/demo", strings.NewReader(string(body)))
			r.Header.Set("X-GitHub-Event", tc.event)
			r.Header.Set("X-Hub-Signature-256", ghSig(testWebhookSecret, body))
			w := httptest.NewRecorder()
			s.ServeHTTP(w, r)

			if w.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body=%s", w.Code, tc.wantStatus, w.Body.String())
			}
			if got := verified.Load(); got != 1 {
				t.Errorf("OnWebhookVerified calls = %d, want 1", got)
			}
			if got := gotLoop.Load().(string); got != "demo" {
				t.Errorf("OnWebhookVerified loop = %q, want \"demo\"", got)
			}
		})
	}
}

// An unverifiable delivery proves nothing: anyone can POST. Issue #964.
func TestWebhookVerifiedCallbackSkippedOnBadSignature(t *testing.T) {
	s, _, _ := newTestServerForWebhook(t, true)
	verified := new(atomic.Int32)
	s.cfg.OnWebhookVerified = func(string) { verified.Add(1) }

	body := []byte(`{"repository":{"full_name":"guettli/agentloop"}}`)
	r := httptest.NewRequest(http.MethodPost, "/webhooks/demo", strings.NewReader(string(body)))
	r.Header.Set("X-GitHub-Event", "issues")
	r.Header.Set("X-Hub-Signature-256", ghSig("wrong-secret-but-long", body))
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)

	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", w.Code)
	}
	if got := verified.Load(); got != 0 {
		t.Errorf("OnWebhookVerified calls = %d, want 0", got)
	}
}

// --- push deliveries for repo-triggered jobs (issue #1224) ---

// pushServer builds a Server whose demo loop optionally opts into
// repo-triggered jobs, and wires every callback the push path must NOT touch
// so a regression shows up as a count rather than a silent behaviour change.
type pushProbe struct {
	repoPush   *atomic.Int32
	webhook    *atomic.Int32
	dirty      *atomic.Int32
	hint       *atomic.Int32
	openedAck  *atomic.Int32
	lastLoop   *atomic.Value
	httpServer *Server
}

func newPushServer(t *testing.T, repoTriggeredJobs bool) *pushProbe {
	t.Helper()
	loopDir := t.TempDir()
	dataDir := t.TempDir()
	storeDir := t.TempDir()

	if err := os.MkdirAll(filepath.Join(loopDir, "demo", "prompts"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfgYAML := "repoURL: https://github.com/guettli/agentloop\nusernames: [alice]\nwebhookSecret: " + testWebhookSecret + "\n"
	if repoTriggeredJobs {
		cfgYAML += "repoTriggeredJobs: true\n"
	}
	if err := os.WriteFile(filepath.Join(loopDir, "demo", "config.yaml"), []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(loopDir, "demo", "prompts", "plan.md"),
		[]byte("---\ninputLabel: loop/plan\ninProcessLabel: loop/plan-in-process\noutputLabel: loop/plan-done\n---\nBody.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	p := &pushProbe{
		repoPush:  new(atomic.Int32),
		webhook:   new(atomic.Int32),
		dirty:     new(atomic.Int32),
		hint:      new(atomic.Int32),
		openedAck: new(atomic.Int32),
		lastLoop:  new(atomic.Value),
	}
	p.lastLoop.Store("")

	cfg := Config{
		RPID:      "localhost",
		Origins:   []string{"http://localhost"},
		Data:      NewData(storeFromDir(t, loopDir), dataDir),
		Store:     store.New(storeDir),
		OTelStore: otelstore.NewMemoryStore(),
		OnWebhook: func(string) { p.webhook.Add(1) },
		OnRepoPush: func(name string) {
			p.repoPush.Add(1)
			p.lastLoop.Store(name)
		},
		OnWebhookDirty: func(string, webhook.Event, []byte) { p.dirty.Add(1) },
		OnWebhookHint:  func(string, webhook.Event, []byte) { p.hint.Add(1) },
		OnIssueOpened:  func(string, int) { p.openedAck.Add(1) },
	}
	s, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	s.SetClock(func() time.Time { return time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC) })
	p.httpServer = s
	return p
}

func (p *pushProbe) deliver(t *testing.T, event string, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/webhooks/demo", strings.NewReader(string(body)))
	r.Header.Set("X-GitHub-Event", event)
	r.Header.Set("X-Hub-Signature-256", ghSig(testWebhookSecret, body))
	w := httptest.NewRecorder()
	p.httpServer.ServeHTTP(w, r)
	return w
}

var pushBody = []byte(`{"ref":"refs/heads/main","repository":{"full_name":"guettli/agentloop"}}`)

func TestWebhookPushWakesRepoTriggerScanWhenOptedIn(t *testing.T) {
	p := newPushServer(t, true)
	w := p.deliver(t, "push", pushBody)
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202; body = %q", w.Code, w.Body.String())
	}
	if got := p.repoPush.Load(); got != 1 {
		t.Errorf("OnRepoPush calls = %d, want 1", got)
	}
	if got := p.lastLoop.Load(); got != "demo" {
		t.Errorf("OnRepoPush loop = %v, want \"demo\"", got)
	}
}

// The whole point of the separate path: a push must not drag the full tick
// (and its forge quota) along with it.
func TestWebhookPushDoesNotTriggerTheIssueLanePath(t *testing.T) {
	p := newPushServer(t, true)
	if w := p.deliver(t, "push", pushBody); w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", w.Code)
	}
	for _, c := range []struct {
		name string
		got  int32
	}{
		{"OnWebhook", p.webhook.Load()},
		{"OnWebhookDirty", p.dirty.Load()},
		{"OnWebhookHint", p.hint.Load()},
		{"OnIssueOpened", p.openedAck.Load()},
	} {
		if c.got != 0 {
			t.Errorf("%s calls = %d, want 0 — a push must take the narrow path only", c.name, c.got)
		}
	}
}

// The subscription side never asks for push on a loop without the feature, so
// one arriving is a hand-configured hook or a leftover from the flag being
// turned off. Dropping it is what keeps issue #616's quota work intact.
func TestWebhookPushWithoutOptInReturns204(t *testing.T) {
	p := newPushServer(t, false)
	w := p.deliver(t, "push", pushBody)
	if w.Code != http.StatusNoContent {
		t.Errorf("status = %d, want 204", w.Code)
	}
	if got := p.repoPush.Load(); got != 0 {
		t.Errorf("OnRepoPush calls = %d, want 0", got)
	}
	if got := p.webhook.Load(); got != 0 {
		t.Errorf("OnWebhook calls = %d, want 0", got)
	}
}

func TestWebhookPushRepoMismatchReturns400(t *testing.T) {
	p := newPushServer(t, true)
	body := []byte(`{"ref":"refs/heads/main","repository":{"full_name":"someone/other"}}`)
	w := p.deliver(t, "push", body)
	if w.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", w.Code)
	}
	if got := p.repoPush.Load(); got != 0 {
		t.Errorf("OnRepoPush calls = %d, want 0", got)
	}
}

// An opted-in loop must still take the normal path for everything else.
func TestWebhookIssueEventStillTakesTheFullPathOnOptedInLoop(t *testing.T) {
	p := newPushServer(t, true)
	body := []byte(`{"action":"labeled","repository":{"full_name":"guettli/agentloop"}}`)
	if w := p.deliver(t, "issues", body); w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", w.Code)
	}
	if got := p.webhook.Load(); got != 1 {
		t.Errorf("OnWebhook calls = %d, want 1", got)
	}
	if got := p.repoPush.Load(); got != 0 {
		t.Errorf("OnRepoPush calls = %d, want 0", got)
	}
}

// A nil OnRepoPush (e.g. read-only `agentloop serve`) must degrade to the
// pre-#1224 behaviour rather than panicking.
func TestWebhookPushWithNoRepoPushCallbackReturns204(t *testing.T) {
	p := newPushServer(t, true)
	p.httpServer.cfg.OnRepoPush = nil
	if w := p.deliver(t, "push", pushBody); w.Code != http.StatusNoContent {
		t.Errorf("status = %d, want 204", w.Code)
	}
}

// Only the head branch can change what the repo-trigger scan sees, so
// everything else must not wake a tick. On a loop whose agents push to their
// own issue branches, this is most pushes (issue #1224).
func TestWebhookPushOnNonHeadBranchReturns204(t *testing.T) {
	for _, ref := range []string{
		"refs/heads/agentloop/issue-42",
		"refs/tags/v1.0.0",
		"refs/heads/release",
	} {
		t.Run(ref, func(t *testing.T) {
			p := newPushServer(t, true)
			body := []byte(`{"ref":"` + ref + `","repository":{"full_name":"guettli/agentloop"}}`)
			if w := p.deliver(t, "push", body); w.Code != http.StatusNoContent {
				t.Errorf("status = %d, want 204", w.Code)
			}
			if got := p.repoPush.Load(); got != 0 {
				t.Errorf("OnRepoPush calls = %d, want 0", got)
			}
		})
	}
}

// A push whose payload names no branch at all must not be taken as the head
// branch by default.
func TestWebhookPushWithoutRefReturns204(t *testing.T) {
	p := newPushServer(t, true)
	body := []byte(`{"repository":{"full_name":"guettli/agentloop"}}`)
	if w := p.deliver(t, "push", body); w.Code != http.StatusNoContent {
		t.Errorf("status = %d, want 204", w.Code)
	}
	if got := p.repoPush.Load(); got != 0 {
		t.Errorf("OnRepoPush calls = %d, want 0", got)
	}
}

// The demo fixture sets no headBranch, so the head-branch comparison has to
// fall back to the same default the loop config does — otherwise every push
// would be filtered out on a loop that never customised it.
func TestWebhookPushUsesDefaultHeadBranchWhenUnset(t *testing.T) {
	p := newPushServer(t, true)
	if w := p.deliver(t, "push", pushBody); w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202 for refs/heads/main on a loop with no explicit headBranch", w.Code)
	}
	if got := p.repoPush.Load(); got != 1 {
		t.Errorf("OnRepoPush calls = %d, want 1", got)
	}
}
