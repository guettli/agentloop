package webui

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/webui/store"
)

// configEndpoints are the four operations the `config` scope gates. Anything
// added to that scope in the spec belongs here too.
var configEndpoints = []struct{ method, path string }{
	{http.MethodGet, "/api/v1/repos/demo/acpx-config"},
	{http.MethodPatch, "/api/v1/repos/demo/acpx-config"},
	{http.MethodPut, "/api/v1/repos/demo/prompts/code"},
	{http.MethodDelete, "/api/v1/repos/demo/prompts/code"},
}

func mintToken(t *testing.T, s *Server, scopes ...string) string {
	t.Helper()
	_, plain, err := s.cfg.Store.NewToken("alice", "t-"+strings.Join(scopes, "-"),
		scopes, time.Time{}, s.now())
	if err != nil {
		t.Fatal(err)
	}
	return plain
}

// status401or403 reports whether the response was an auth rejection, as opposed
// to the request getting through to the handler (which may then 400/404/503 on
// the body or the repo — irrelevant here, since only the scope gate is under
// test).
func authRejected(code int) bool {
	return code == http.StatusUnauthorized || code == http.StatusForbidden
}

// The regression that matters most: `config` was carved out of `act`, and every
// token minted before this change carries `act`. If the implication in
// principal.hasScope is ever dropped, all of them start 403ing here.
func TestConfigEndpointsStillAcceptActTokens(t *testing.T) {
	s, _ := newTestServer(t)
	plain := mintToken(t, s, store.TokenScopeAct)
	for _, e := range configEndpoints {
		t.Run(e.method+" "+e.path, func(t *testing.T) {
			req := httptest.NewRequest(e.method, e.path, strings.NewReader("{}"))
			req.Header.Set("Authorization", "Bearer "+plain)
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			s.ServeHTTP(w, req)
			if authRejected(w.Code) {
				t.Fatalf("an act token was rejected with %d — the act=>config implication is broken. body=%s",
					w.Code, w.Body.String())
			}
		})
	}
}

func TestConfigTokenReachesConfigEndpoints(t *testing.T) {
	s, _ := newTestServer(t)
	plain := mintToken(t, s, store.TokenScopeConfig)
	for _, e := range configEndpoints {
		t.Run(e.method+" "+e.path, func(t *testing.T) {
			req := httptest.NewRequest(e.method, e.path, strings.NewReader("{}"))
			req.Header.Set("Authorization", "Bearer "+plain)
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			s.ServeHTTP(w, req)
			if authRejected(w.Code) {
				t.Fatalf("a config token was rejected with %d. body=%s", w.Code, w.Body.String())
			}
		})
	}
}

// The point of the scope: a config token must not reach the rest of `act`, and
// especially not the three endpoints that escalate.
func TestConfigTokenRefusedOnActEndpoints(t *testing.T) {
	s, _ := newTestServer(t)
	plain := mintToken(t, s, store.TokenScopeConfig)
	actEndpoints := []struct{ method, path string }{
		// The escalation paths this scope exists to close.
		{http.MethodPost, "/api/v1/tokens"},
		{http.MethodPost, "/api/v1/passkeys/pending/bob/approve"},
		{http.MethodDelete, "/api/v1/tokens/abc"},
		// A representative sample of the rest.
		{http.MethodPost, "/api/v1/loops/demo/issues/1/transition"},
		{http.MethodPost, "/api/v1/loops/demo/issues/1/urgent"},
		{http.MethodPost, "/api/v1/loops/demo/issues/1/comments"},
		{http.MethodPost, "/api/v1/loops/demo/issues/1/abandon"},
		{http.MethodPut, "/api/v1/me/forge"},
	}
	for _, e := range actEndpoints {
		t.Run(e.method+" "+e.path, func(t *testing.T) {
			req := httptest.NewRequest(e.method, e.path, strings.NewReader("{}"))
			req.Header.Set("Authorization", "Bearer "+plain)
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			s.ServeHTTP(w, req)
			if w.Code != http.StatusForbidden {
				t.Errorf("status %d, want 403 — a config token reached an act endpoint. body=%s",
					w.Code, w.Body.String())
			}
		})
	}
}

// The implication must not run backwards, which is the whole safety property.
func TestConfigDoesNotImplyAct(t *testing.T) {
	p := &principal{scopes: []string{store.TokenScopeRead, store.TokenScopeConfig}}
	if p.hasScope(store.TokenScopeAct) {
		t.Error("config satisfied act — the implication is bidirectional, which defeats the scope")
	}
	if !p.hasScope(store.TokenScopeConfig) {
		t.Error("config did not satisfy config")
	}
	act := &principal{scopes: []string{store.TokenScopeRead, store.TokenScopeAct}}
	if !act.hasScope(store.TokenScopeConfig) {
		t.Error("act did not satisfy config — every pre-existing token breaks")
	}
	if !act.hasScope(store.TokenScopeAct) {
		t.Error("act did not satisfy act")
	}
	readOnly := &principal{scopes: []string{store.TokenScopeRead}}
	if readOnly.hasScope(store.TokenScopeConfig) || readOnly.hasScope(store.TokenScopeAct) {
		t.Error("a read-only token satisfied a write scope")
	}
}

// A read-only token must still be refused on the config endpoints — they are
// writes (and the acpx-config GET is scope-gated because it can carry secrets).
func TestReadTokenRefusedOnConfigEndpoints(t *testing.T) {
	s, _ := newTestServer(t)
	plain := mintToken(t, s, store.TokenScopeRead)
	for _, e := range configEndpoints {
		t.Run(e.method+" "+e.path, func(t *testing.T) {
			req := httptest.NewRequest(e.method, e.path, strings.NewReader("{}"))
			req.Header.Set("Authorization", "Bearer "+plain)
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			s.ServeHTTP(w, req)
			if w.Code != http.StatusForbidden {
				t.Errorf("status %d, want 403 — body=%s", w.Code, w.Body.String())
			}
			if !strings.Contains(w.Body.String(), store.TokenScopeConfig) {
				t.Errorf("body %q does not name the missing scope", w.Body.String())
			}
		})
	}
}

// A bootstrap token can carry the narrow scope, which is the combination the
// whole exercise is for: a declared credential that edits config and nothing else.
func TestBootstrapTokenWithConfigScope(t *testing.T) {
	s, _ := newTestServer(t)
	const plain = "agl_config_only_env"
	withBootstrapTokens(t, s, "seats:config:"+bootstrapHash(plain)+":codeN")

	req := httptest.NewRequest(http.MethodGet, "/api/v1/repos/demo/acpx-config", nil)
	req.Header.Set("Authorization", "Bearer "+plain)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if authRejected(w.Code) {
		t.Fatalf("config-scoped bootstrap token rejected with %d: %s", w.Code, w.Body.String())
	}

	// ...and still cannot mint successors, the escalation that made `act`
	// unsuitable for a credential at rest in an agent's home.
	mint := httptest.NewRequest(http.MethodPost, "/api/v1/tokens",
		strings.NewReader(`{"name":"child","scopes":["act"]}`))
	mint.Header.Set("Authorization", "Bearer "+plain)
	mint.Header.Set("Content-Type", "application/json")
	mw := httptest.NewRecorder()
	s.ServeHTTP(mw, mint)
	if mw.Code != http.StatusForbidden {
		t.Fatalf("a config-scoped token minted a token: status %d, body=%s", mw.Code, mw.Body.String())
	}
}
