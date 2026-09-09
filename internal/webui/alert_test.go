package webui

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/alert"
	"github.com/guettli/agentloop/internal/webui/store"
	"github.com/guettli/otelhouseview/otelstore"
)

const alertFiringBody = `{
  "version": "4",
  "status": "firing",
  "groupLabels": {"alertname": "HighMemory"},
  "commonLabels": {"alertname": "HighMemory", "severity": "critical"},
  "alerts": [{"status": "firing", "labels": {"pod": "api-0"}, "startsAt": "2026-09-04T14:30:00Z", "fingerprint": "abc123"}]
}`

// newTestServerForAlert returns a Server backed by two loops: "demo" opts into
// the SRE receiver (sreAlertsEnabled + webhookSecret), "off" does not. The
// boolean toggles whether an OnAlert callback is wired (false simulates a
// read-only serve). It returns the server, a pointer to the last notification
// the callback saw, and a call counter.
func newTestServerForAlert(t *testing.T, withCallback bool) (*Server, *atomic.Value, *atomic.Int32) {
	t.Helper()
	loopDir := t.TempDir()
	dataDir := t.TempDir()
	storeDir := t.TempDir()

	writeLoop := func(name, extra string) {
		if err := os.MkdirAll(filepath.Join(loopDir, name, "prompts"), 0o755); err != nil {
			t.Fatal(err)
		}
		cfg := "repoURL: https://github.com/guettli/agentloop\nusernames: [alice]\nwebhookSecret: " + testWebhookSecret + "\n" + extra
		if err := os.WriteFile(filepath.Join(loopDir, name, "config.yaml"), []byte(cfg), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(loopDir, name, "prompts", "plan.md"),
			[]byte("---\ninputLabel: loop/plan\ninProcessLabel: loop/plan-in-process\noutputLabel: loop/plan-done\n---\nBody.\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeLoop("demo", "sreAlertsEnabled: true\n")
	writeLoop("off", "")

	cfg := Config{
		RPID:      "localhost",
		Origins:   []string{"http://localhost"},
		Data:      NewData(storeFromDir(t, loopDir), dataDir),
		Store:     store.New(storeDir),
		OTelStore: otelstore.NewMemoryStore(),
	}
	last := new(atomic.Value)
	calls := new(atomic.Int32)
	if withCallback {
		cfg.OnAlert = func(_ context.Context, name string, n *alert.Notification) error {
			calls.Add(1)
			last.Store(n)
			return nil
		}
	}
	s, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	s.SetClock(func() time.Time { return time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC) })
	return s, last, calls
}

func alertRequest(loop, token, body string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/alerts/"+loop, strings.NewReader(body))
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	return r
}

func TestAlertReadOnlyServerReturns503(t *testing.T) {
	s, _, calls := newTestServerForAlert(t, false)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, alertRequest("demo", testWebhookSecret, alertFiringBody))
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", w.Code)
	}
	if calls.Load() != 0 {
		t.Errorf("OnAlert calls = %d, want 0", calls.Load())
	}
}

func TestAlertUnknownLoopReturns404(t *testing.T) {
	s, _, _ := newTestServerForAlert(t, true)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, alertRequest("nope", testWebhookSecret, alertFiringBody))
	if w.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404", w.Code)
	}
}

func TestAlertNotEnabledReturns503(t *testing.T) {
	s, _, calls := newTestServerForAlert(t, true)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, alertRequest("off", testWebhookSecret, alertFiringBody))
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503 (loop not opted in)", w.Code)
	}
	if calls.Load() != 0 {
		t.Errorf("OnAlert calls = %d, want 0", calls.Load())
	}
}

func TestAlertBadTokenReturns401(t *testing.T) {
	s, _, calls := newTestServerForAlert(t, true)
	for _, tok := range []string{"", "wrong-secret"} {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, alertRequest("demo", tok, alertFiringBody))
		if w.Code != http.StatusUnauthorized {
			t.Errorf("token %q: status = %d, want 401", tok, w.Code)
		}
	}
	if calls.Load() != 0 {
		t.Errorf("OnAlert calls = %d, want 0", calls.Load())
	}
}

func TestAlertBadPayloadReturns400(t *testing.T) {
	s, _, calls := newTestServerForAlert(t, true)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, alertRequest("demo", testWebhookSecret, `{"status":"firing","alerts":[]}`))
	if w.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", w.Code)
	}
	if calls.Load() != 0 {
		t.Errorf("OnAlert calls = %d, want 0", calls.Load())
	}
}

func TestAlertFiringAccepted(t *testing.T) {
	s, last, calls := newTestServerForAlert(t, true)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, alertRequest("demo", testWebhookSecret, alertFiringBody))
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202; body=%s", w.Code, w.Body.String())
	}
	if calls.Load() != 1 {
		t.Fatalf("OnAlert calls = %d, want 1", calls.Load())
	}
	n, _ := last.Load().(*alert.Notification)
	if n == nil || n.AlertName() != "HighMemory" || !n.Firing() {
		t.Errorf("callback saw %+v, want firing HighMemory", n)
	}
}
