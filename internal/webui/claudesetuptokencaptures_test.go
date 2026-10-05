package webui

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/agent"
)

// TestCaptureEndpointRendersTheScreen: the capture exists so a lost credential
// can be recovered, and that is worth nothing if reading it needs root SSH to
// the node — which is what recovering the 2026-10-05 capture actually took. The
// endpoint must render it, including a token the renderer wrote out of order,
// since that is the case captures are written for.
func TestCaptureEndpointRendersTheScreen(t *testing.T) {
	s, home := newSetupTokenServer(t, time.Now())
	raw := mintSuccessScreenOutOfOrder(testSetupToken)
	capture, _, err := agent.WriteStagedClaudeSetupTokenCapture(home, []byte(raw), "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	name := filepath.Base(capture)

	w := authedAPI(t, s, http.MethodGet, "/api/v1/claude-auth/setup-token/captures/"+name, "")

	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), testSetupToken) {
		t.Errorf("the rendered capture does not show the token:\n%s", w.Body.String())
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Errorf("Content-Type = %q, want text/plain so a browser shows it", ct)
	}
	// And the listing points at it.
	l := authedAPI(t, s, http.MethodGet, "/api/v1/claude-auth/setup-token/captures", "")
	if !strings.Contains(l.Body.String(), name) {
		t.Errorf("the listing does not mention %s: %s", name, l.Body.String())
	}
}

// TestCaptureEndpointRefusesEverythingElse: it serves a credential, so it must
// be gated like every other setup-token entry point and must not be talked into
// reading another file.
func TestCaptureEndpointRefusesEverythingElse(t *testing.T) {
	s, home := newSetupTokenServer(t, time.Now())
	if err := os.WriteFile(filepath.Join(home, "secret.txt"), []byte("not yours"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{
		"../secret.txt", "..%2Fsecret.txt", "capture-x.pty/../../secret.txt",
		"token-20261005T113655Z.json", "capture-20261005T113655Z.screen.txt", "", ".",
	} {
		w := authedAPI(t, s, http.MethodGet, "/api/v1/claude-auth/setup-token/captures/"+name, "")
		if w.Code == http.StatusOK && strings.Contains(w.Body.String(), "not yours") {
			t.Errorf("%q served a file outside the captures: %s", name, w.Body.String())
		}
	}

	// Unauthenticated: refused.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/claude-auth/setup-token/captures", nil)
	rec := httptest.NewRecorder()
	s.mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("anonymous listing returned %d, want 401", rec.Code)
	}

	// Gate closed: absent entirely.
	t.Setenv(claudeSetupTokenGateEnvVar, "")
	if w := authedAPI(t, s, http.MethodGet, "/api/v1/claude-auth/setup-token/captures", ""); w.Code != http.StatusNotFound {
		t.Errorf("with the gate closed the listing returned %d, want 404", w.Code)
	}
}
