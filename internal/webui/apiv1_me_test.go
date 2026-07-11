package webui

import (
	"net/http"
	"strings"
	"testing"

	"github.com/guettli/agentloop/internal/forgeauth"
	"github.com/guettli/agentloop/internal/webui/apiv1"
)

func TestGetMeNoForge(t *testing.T) {
	s, _, _ := newActionTestServer(t)
	w := authedAPI(t, s, http.MethodGet, "/api/v1/me", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	var got apiv1.MeView
	decode(t, w, &got)
	if got.AgentloopUser != "alice" {
		t.Errorf("agentloopUser = %q, want alice", got.AgentloopUser)
	}
	if got.Forge != nil {
		t.Errorf("forge = %+v, want nil", got.Forge)
	}
}

func TestConnectForgeHappyPath(t *testing.T) {
	s, _, fv := newActionTestServer(t)
	body := `{"provider":"github","domain":"github.com","token":"ghp_xyz"}`
	w := authedAPI(t, s, http.MethodPut, "/api/v1/me/forge", body)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	var got apiv1.ForgeIdentityView
	decode(t, w, &got)
	if got.Login != "alice" || got.Provider != "github" || got.Domain != "github.com" {
		t.Errorf("identity = %+v", got)
	}
	// The verifier saw the submitted credentials.
	if fv.gotToken != "ghp_xyz" || fv.gotProvider != "github" {
		t.Errorf("verifier got provider=%q token=%q", fv.gotProvider, fv.gotToken)
	}
	// The PAT is never echoed.
	if w.Body.Len() > 0 && containsSecret(w.Body.String()) {
		t.Errorf("response body leaked the token: %s", w.Body.String())
	}

	// GET /me now reflects the connection.
	w2 := authedAPI(t, s, http.MethodGet, "/api/v1/me", "")
	var me apiv1.MeView
	decode(t, w2, &me)
	if me.Forge == nil || me.Forge.Login != "alice" {
		t.Errorf("me.forge = %+v, want login alice", me.Forge)
	}
}

func TestConnectForgeBadToken(t *testing.T) {
	s, _, fv := newActionTestServer(t)
	fv.err = forgeauth.ErrInvalidToken
	w := authedAPI(t, s, http.MethodPut, "/api/v1/me/forge",
		`{"provider":"github","domain":"github.com","token":"bad"}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400 — body=%s", w.Code, w.Body.String())
	}
}

func TestConnectForgeMissingFields(t *testing.T) {
	s, _, _ := newActionTestServer(t)
	w := authedAPI(t, s, http.MethodPut, "/api/v1/me/forge",
		`{"provider":"github","domain":"","token":"x"}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400 — body=%s", w.Code, w.Body.String())
	}
}

func TestConnectForgeNoEncKey(t *testing.T) {
	// A server without an encryption key rejects connect with a clear 400
	// that points operators at the docs section explaining the toggle.
	s, _ := newTestServer(t)
	w := authedAPI(t, s, http.MethodPut, "/api/v1/me/forge",
		`{"provider":"github","domain":"github.com","token":"x"}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400 — body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "/docs/web-ui#forge-identities") {
		t.Errorf("body does not link to the docs section: %s", w.Body.String())
	}
}

func TestDisconnectForge(t *testing.T) {
	s, _, _ := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")
	w := authedAPI(t, s, http.MethodDelete, "/api/v1/me/forge", "")
	if w.Code != http.StatusNoContent {
		t.Fatalf("status %d, want 204 — body=%s", w.Code, w.Body.String())
	}
	if _, ok, _ := s.cfg.Store.GetForgeIdentity("alice"); ok {
		t.Error("identity still present after disconnect")
	}
	// Disconnect is idempotent.
	w2 := authedAPI(t, s, http.MethodDelete, "/api/v1/me/forge", "")
	if w2.Code != http.StatusNoContent {
		t.Fatalf("second disconnect status %d, want 204", w2.Code)
	}
}

// containsSecret reports whether the stored PAT plaintext appears verbatim in s.
func containsSecret(s string) bool {
	for _, secret := range []string{"ghp_xyz", "agl_user_pat"} {
		for i := 0; i+len(secret) <= len(s); i++ {
			if s[i:i+len(secret)] == secret {
				return true
			}
		}
	}
	return false
}
