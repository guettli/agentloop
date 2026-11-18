package webui

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/webui/store"
)

// Hand-registered routes are outside the generated apiAuth middleware, so
// each mutating one must check scopes itself (#1532). This walks every
// mux registration in the package: a mutating route is public on purpose,
// browser-only, or refuses a read token and lets an act token through; a
// registration without a literal "METHOD /path" must be listed with a reason.
func TestHandRoutesRefuseReadToken(t *testing.T) {
	public := map[string]string{
		"POST /logout":                 "ends the caller's own session",
		"POST /auth/register/begin":    "passkey registration, pre-login",
		"POST /auth/register/finish":   "passkey registration, pre-login",
		"POST /auth/login/begin":       "passkey login, pre-login",
		"POST /auth/login/finish":      "passkey login, pre-login",
		"POST /webhooks/{loop}":        "forge webhook, HMAC-signed",
		"POST /alerts/{loop}":          "alert webhook, own secret",
		"POST /api/v1/cli-login/start": "device login, unauthenticated by design",
		"POST /api/v1/cli-login/poll":  "device login, the device code is the credential",
	}
	// Routes that take a browser session and refuse every bearer token.
	browserOnly := map[string]string{
		"POST /api/v1/cli-login/lookup": "approval page of agentloop login",
		"POST /api/v1/cli-login/decide": "approval page of agentloop login",
	}
	// Registrations whose pattern is not a "METHOD /path" literal.
	nonLiteral := map[string]string{
		`workspaceGitPrefix+"{repo}/{op...}"`: "read-only git proxy with its own per-repo token (workspace_git.go)",
		`ExplorePrefix+"/"`:                   "sessionGuard; read-only SQL explorer",
		`"GET "+ExplorePrefix`:                "redirect to the explorer",
	}
	// Every registration in the package, whatever its form.
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	reg := regexp.MustCompile(`mux\.Handle(?:Func)?\((.+?),\s`)
	var mutating []string
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range reg.FindAllStringSubmatch(string(src), -1) {
			arg := m[1]
			if _, ok := nonLiteral[arg]; ok {
				continue
			}
			pattern, err := strconv.Unquote(arg)
			if err != nil {
				t.Errorf("%s: route %s is not a string literal: add it to nonLiteral with the reason it is safe", f, arg)
				continue
			}
			method, _, _ := strings.Cut(pattern, " ")
			switch method {
			case "POST", "PUT", "PATCH", "DELETE":
				mutating = append(mutating, pattern)
			case "GET", "HEAD":
			default:
				t.Errorf("%s: route %q has no method: add it to nonLiteral with the reason it is safe", f, pattern)
			}
		}
	}
	if len(mutating) < 10 {
		t.Fatalf("found only %d mutating routes; did the registration style change?", len(mutating))
	}

	t.Setenv(claudeSetupTokenGateEnvVar, claudeSetupTokenGateValue)
	s, _ := newTestServer(t)
	token := func(scope string) string {
		_, plain, err := s.cfg.Store.NewToken("alice", "t-"+scope, []string{scope}, time.Time{}, s.now())
		if err != nil {
			t.Fatal(err)
		}
		return plain
	}
	readTok, actTok := token(store.TokenScopeRead), token(store.TokenScopeAct)
	do := func(method, path, tok string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		return rec
	}
	for _, route := range mutating {
		method, path, _ := strings.Cut(route, " ")
		path = strings.NewReplacer("{loop}", "demo", "{name}", "x").Replace(path)
		if _, ok := public[route]; ok {
			continue
		}
		if _, ok := browserOnly[route]; ok {
			if rec := do(method, path, actTok); rec.Code != http.StatusUnauthorized {
				t.Errorf("%s with an act token: %d, want 401 (browser session only)", route, rec.Code)
			}
			continue
		}
		if rec := do(method, path, readTok); rec.Code != http.StatusForbidden {
			t.Errorf("%s with a read token: %d %s, want 403", route, rec.Code, strings.TrimSpace(rec.Body.String()))
		}
		// The scope check lets act through (the handler may still refuse
		// the empty body, but not for lack of scope).
		if rec := do(method, path, actTok); rec.Code == http.StatusForbidden || rec.Code == http.StatusUnauthorized {
			t.Errorf("%s with an act token: %d %s", route, rec.Code, strings.TrimSpace(rec.Body.String()))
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
