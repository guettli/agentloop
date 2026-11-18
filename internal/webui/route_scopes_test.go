package webui

import (
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/webui/store"
)

// Hand-registered routes are outside the generated apiAuth middleware, so
// each mutating one must check scopes itself (#1532). This walks every
// hand-registered POST/PUT/PATCH/DELETE route in server.go: a route is either
// public on purpose (listed with the reason) or refuses a read-only token.
func TestHandRoutesRefuseReadToken(t *testing.T) {
	public := map[string]string{
		"POST /logout":                  "ends the caller's own session",
		"POST /auth/register/begin":     "passkey registration, pre-login",
		"POST /auth/register/finish":    "passkey registration, pre-login",
		"POST /auth/login/begin":        "passkey login, pre-login",
		"POST /auth/login/finish":       "passkey login, pre-login",
		"POST /webhooks/{loop}":         "forge webhook, HMAC-signed",
		"POST /alerts/{loop}":           "alert webhook, own secret",
		"POST /api/v1/cli-login/start":  "device login, unauthenticated by design",
		"POST /api/v1/cli-login/poll":   "device login, the device code is the credential",
		"POST /api/v1/cli-login/lookup": "browser session only (clilogin_test.go)",
		"POST /api/v1/cli-login/decide": "browser session only (clilogin_test.go)",
	}
	src, err := os.ReadFile("server.go")
	if err != nil {
		t.Fatal(err)
	}
	routes := regexp.MustCompile(`s\.mux\.Handle(?:Func)?\("((?:POST|PUT|PATCH|DELETE) [^"]+)"`).FindAllStringSubmatch(string(src), -1)
	if len(routes) < 10 {
		t.Fatalf("found only %d mutating routes; did the registration style change?", len(routes))
	}

	t.Setenv(claudeSetupTokenGateEnvVar, claudeSetupTokenGateValue)
	s, _ := newTestServer(t)
	_, readTok, err := s.cfg.Store.NewToken("alice", "ro", []string{store.TokenScopeRead}, time.Time{}, s.now())
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range routes {
		route := m[1]
		if _, ok := public[route]; ok {
			continue
		}
		method, path, _ := strings.Cut(route, " ")
		path = strings.NewReplacer("{loop}", "demo", "{name}", "x").Replace(path)
		req := httptest.NewRequest(method, path, strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+readTok)
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s with a read token: %d %s, want 403", route, rec.Code, strings.TrimSpace(rec.Body.String()))
		}
	}
	// The setup-token captures can hold a credential: not for read tokens.
	for _, p := range []string{"/api/v1/claude-auth/setup-token/captures", "/api/v1/claude-auth/setup-token/captures/x"} {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		req.Header.Set("Authorization", "Bearer "+readTok)
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("GET %s with a read token: %d, want 403", p, rec.Code)
		}
	}
}
