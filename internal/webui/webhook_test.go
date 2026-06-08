package webui

import (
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

	"github.com/guettli/agentloop/internal/webui/store"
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
		RPID:    "localhost",
		Origins: []string{"http://localhost"},
		Data:    NewData(loopDir, dataDir),
		Store:   store.New(storeDir),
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
	s, _, loopDir := newTestServerForWebhook(t, true)
	// Rewrite the config without a webhookSecret.
	if err := os.WriteFile(filepath.Join(loopDir, "demo", "config.yaml"),
		[]byte("repoURL: https://github.com/guettli/agentloop\nusernames: [alice]\n"),
		0o644); err != nil {
		t.Fatal(err)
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
