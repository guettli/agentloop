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
	// It can hold a credential: it must not be cached or sniffed into something
	// a page could read.
	if cc := w.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}
	if x := w.Header().Get("X-Content-Type-Options"); x != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q, want nosniff", x)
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

	// Names that REACH the handler: it must reject them itself. (The encoded
	// slash arrives decoded in PathValue, so this is the live traversal case.)
	for _, name := range []string{
		"..%2Fsecret.txt", "..%252Fsecret.txt", "%2e%2e%2fsecret.txt",
		"token-20261005T113655Z.json", "capture-20261005T113655Z.screen.txt",
		"capture-20261005T113655Z.pty.tmp", "CAPTURE-20261005T113655Z.PTY",
	} {
		w := authedAPI(t, s, http.MethodGet, "/api/v1/claude-auth/setup-token/captures/"+name, "")
		if w.Code != http.StatusBadRequest {
			t.Errorf("%q returned %d, want 400 from the name check: %s", name, w.Code, w.Body.String())
		}
		if strings.Contains(w.Body.String(), "not yours") {
			t.Errorf("%q served a file outside the captures", name)
		}
	}

	// Names ServeMux cleans away before the handler sees them: asserting 400
	// here would be asserting nothing, so assert what actually happens and that
	// no content escapes either way.
	for _, name := range []string{"../secret.txt", "capture-x.pty/../../secret.txt", ".", ""} {
		w := authedAPI(t, s, http.MethodGet, "/api/v1/claude-auth/setup-token/captures/"+name, "")
		if w.Code == http.StatusOK {
			t.Errorf("%q was served (%d): %s", name, w.Code, w.Body.String())
		}
		if strings.Contains(w.Body.String(), "not yours") {
			t.Errorf("%q leaked a file outside the captures", name)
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

// TestCaptureReadRequiresAuthAndTheGate: this handler can return a credential,
// so its gating is the thing most worth pinning — and deleting the check used to
// leave the whole suite green.
func TestCaptureReadRequiresAuthAndTheGate(t *testing.T) {
	s, home := newSetupTokenServer(t, time.Now())
	capture, _, err := agent.WriteStagedClaudeSetupTokenCapture(home,
		[]byte(mintSuccessScreen("1 year", testSetupToken)), "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	path := "/api/v1/claude-auth/setup-token/captures/" + filepath.Base(capture)

	// Anonymous: refused, and nothing of the token in the body.
	req := httptest.NewRequest(http.MethodGet, path, nil)
	rec := httptest.NewRecorder()
	s.mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("anonymous read returned %d, want 401", rec.Code)
	}
	if strings.Contains(rec.Body.String(), testSetupToken[:24]) {
		t.Errorf("an anonymous read leaked the token: %s", rec.Body.String())
	}

	// Authenticated and gated open: served.
	if w := authedAPI(t, s, http.MethodGet, path, ""); w.Code != http.StatusOK {
		t.Fatalf("authenticated read returned %d, body=%s", w.Code, w.Body.String())
	}

	// Gate closed: the endpoint is not part of this daemon's surface.
	t.Setenv(claudeSetupTokenGateEnvVar, "")
	w := authedAPI(t, s, http.MethodGet, path, "")
	if w.Code != http.StatusNotFound {
		t.Errorf("with the gate closed the read returned %d, want 404", w.Code)
	}
	if strings.Contains(w.Body.String(), testSetupToken[:24]) {
		t.Errorf("a gated-off read leaked the token: %s", w.Body.String())
	}
}

// TestCapturesFailWhenHomeIsUnset: ClaudeStagedSetupTokenDir("") is RELATIVE, so
// an unset HOME would make the listing read the daemon's working directory and
// answer "No staged captures" — a safety-net endpoint reporting a false
// all-clear, which is the failure shape that cost three credentials.
func TestCapturesFailWhenHomeIsUnset(t *testing.T) {
	s, home := newSetupTokenServer(t, time.Now())
	if _, _, err := agent.WriteStagedClaudeSetupTokenCapture(home,
		[]byte(mintSuccessScreen("1 year", testSetupToken)), "", time.Now()); err != nil {
		t.Fatal(err)
	}
	s.claudeAuth.home = ""

	for _, path := range []string{
		"/api/v1/claude-auth/setup-token/captures",
		"/api/v1/claude-auth/setup-token/captures/capture-20261005T113655Z.pty",
	} {
		w := authedAPI(t, s, http.MethodGet, path, "")
		if w.Code == http.StatusOK {
			t.Errorf("%s answered 200 with no HOME: %s", path, w.Body.String())
		}
		if strings.Contains(w.Body.String(), "No staged captures") {
			t.Errorf("%s reported a false all-clear with no HOME", path)
		}
	}
}

// TestCaptureReadRefusesASymlink: the anchored name pattern is the only other
// boundary on this directory, so a symlink planted under a capture's name must
// not be followed — in the listing or the read.
func TestCaptureReadRefusesASymlink(t *testing.T) {
	s, home := newSetupTokenServer(t, time.Now())
	dir := agent.ClaudeStagedSetupTokenDir(home)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(home, "secret.txt")
	if err := os.WriteFile(secret, []byte("not yours"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "capture-88888888T000000Z.pty")
	if err := os.Symlink(secret, link); err != nil {
		t.Skipf("cannot create a symlink here: %v", err)
	}

	w := authedAPI(t, s, http.MethodGet, "/api/v1/claude-auth/setup-token/captures/capture-88888888T000000Z.pty", "")
	if strings.Contains(w.Body.String(), "not yours") {
		t.Errorf("a symlink was followed: %d %s", w.Code, w.Body.String())
	}
	l := authedAPI(t, s, http.MethodGet, "/api/v1/claude-auth/setup-token/captures", "")
	if strings.Contains(l.Body.String(), "capture-88888888T000000Z.pty") {
		t.Errorf("the listing offers a symlink: %s", l.Body.String())
	}
}

// TestCaptureReadRefusesAnOversizedFile: rendering allocates a row per scroll,
// so a hand-planted megabyte costs seconds of CPU and gigabytes of churn per
// request. A capture of the real flow is a few kilobytes.
func TestCaptureReadRefusesAnOversizedFile(t *testing.T) {
	s, home := newSetupTokenServer(t, time.Now())
	dir := agent.ClaudeStagedSetupTokenDir(home)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	name := "capture-77777777T000000Z.pty"
	if err := os.WriteFile(filepath.Join(dir, name), make([]byte, maxServedCaptureBytes+1), 0o600); err != nil {
		t.Fatal(err)
	}

	w := authedAPI(t, s, http.MethodGet, "/api/v1/claude-auth/setup-token/captures/"+name, "")

	if w.Code == http.StatusOK {
		t.Errorf("an oversized capture was rendered: %d", w.Code)
	}
	if !strings.Contains(w.Body.String(), "limit") {
		t.Errorf("the error does not explain the limit: %s", w.Body.String())
	}
	// The reason describes the file; it must not hand out the leader's paths.
	if strings.Contains(w.Body.String(), agent.ClaudeStagedSetupTokenDir(home)) {
		t.Errorf("the error echoes an absolute leader path: %s", w.Body.String())
	}
}

// TestCaptureReadDoesNotEchoFilesystemErrors: a PathError carries the leader's
// absolute path. Only reasons that describe the FILE — too large, not a regular
// file — are for the operator; everything else belongs in the log.
func TestCaptureReadDoesNotEchoFilesystemErrors(t *testing.T) {
	s, home := newSetupTokenServer(t, time.Now())
	dir := agent.ClaudeStagedSetupTokenDir(home)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	name := "capture-66666666T000000Z.pty"
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
	if os.Geteuid() == 0 {
		t.Skip("running as root: an unreadable file would still be readable")
	}

	w := authedAPI(t, s, http.MethodGet, "/api/v1/claude-auth/setup-token/captures/"+name, "")

	if w.Code != http.StatusInternalServerError {
		t.Errorf("status %d, want 500", w.Code)
	}
	if strings.Contains(w.Body.String(), dir) || strings.Contains(w.Body.String(), "permission denied") {
		t.Errorf("the body echoes the filesystem error: %s", w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "could not read that capture") {
		t.Errorf("the body does not say what happened: %s", w.Body.String())
	}
}
