package webui

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/guettli/agentloop/internal/webui/apiv1"
	"github.com/guettli/agentloop/internal/webui/store"
)

// withBootstrapTokens swaps in a Store carrying the given declaration, so the
// HTTP auth path is exercised exactly as it is in the daemon. apiAuth resolves
// every principal through s.cfg.Store, so replacing it after construction is
// enough.
func withBootstrapTokens(t *testing.T, s *Server, decl string) {
	t.Helper()
	tokens, err := store.ParseBootstrapTokens(decl)
	if err != nil {
		t.Fatalf("ParseBootstrapTokens(%q): %v", decl, err)
	}
	s.cfg.Store = store.New(t.TempDir(), store.WithBootstrapTokens(s.now(), tokens))
}

func bootstrapHash(plaintext string) string {
	sum := sha256.Sum256([]byte(plaintext))
	return hex.EncodeToString(sum[:])
}

// A token the daemon never minted authenticates on the read surface — the whole
// point of issue #1386, since minting needs a WebAuthn session no automation has.
func TestAPIv1BootstrapTokenAuthenticates(t *testing.T) {
	s, _ := newTestServer(t)
	const plain = "agl_declared_in_env"
	withBootstrapTokens(t, s, "seats:read:"+bootstrapHash(plain))

	req := httptest.NewRequest(http.MethodGet, "/api/v1/loops", nil)
	req.Header.Set("Authorization", "Bearer "+plain)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
}

// Scope checking must apply to a bootstrap token exactly as to a minted one:
// declaring a credential in the environment must not be a way around scopes.
func TestAPIv1BootstrapTokenScopeEnforced(t *testing.T) {
	s, _ := newTestServer(t)
	const plain = "agl_read_only_env"
	withBootstrapTokens(t, s, "seats:read:"+bootstrapHash(plain))

	req := httptest.NewRequest(http.MethodPost, "/api/v1/loops/demo/issues/1/urgent", nil)
	req.Header.Set("Authorization", "Bearer "+plain)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("status %d, want 403 — body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "act") {
		t.Errorf("body %q does not name the missing scope", w.Body.String())
	}
}

func TestAPIv1BootstrapTokenWithActPassesScopeCheck(t *testing.T) {
	s, _ := newTestServer(t)
	const plain = "agl_act_env"
	withBootstrapTokens(t, s, "seats:read+act:"+bootstrapHash(plain)+":codeN")

	id, err := store.NewUserHandle()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.cfg.Store.SavePending(&store.Pending{
		User:      store.User{ID: id, Name: "bob", DisplayName: "Bob", CreatedAt: s.now()},
		CreatedAt: s.now(),
	}); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/passkeys/pending/bob/approve", nil)
	req.Header.Set("Authorization", "Bearer "+plain)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
}

// The listing has to include environment-declared tokens, or the operator's only
// inventory of what can authenticate is incomplete.
func TestAPIv1BootstrapTokenAppearsInListing(t *testing.T) {
	s, _ := newTestServer(t)
	const plain = "agl_listed_env"
	withBootstrapTokens(t, s, "seats:read+act:"+bootstrapHash(plain)+":codeN")

	req := httptest.NewRequest(http.MethodGet, "/api/v1/tokens", nil)
	req.Header.Set("Authorization", "Bearer "+plain)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body=%s", w.Code, w.Body.String())
	}
	var got []apiv1.TokenView
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v — body=%s", err, w.Body.String())
	}
	if len(got) != 1 {
		t.Fatalf("listing has %d tokens, want 1: %+v", len(got), got)
	}
	if got[0].Id != store.BootstrapTokenIDPrefix+"seats" {
		t.Errorf("id = %q, want the %q prefix so an operator can tell it apart",
			got[0].Id, store.BootstrapTokenIDPrefix)
	}
	if got[0].Username != "codeN" {
		t.Errorf("username = %q, want codeN", got[0].Username)
	}
	// It just authenticated this request, so the one available detection signal
	// must be populated.
	if got[0].LastUsedAt == nil || got[0].LastUsedAt.IsZero() {
		t.Error("lastUsedAt is empty after the token authenticated")
	}
}

// Revoking must fail loudly rather than report success or 404: the credential
// still exists and still works, and an operator who believed otherwise would
// leave it live.
func TestAPIv1BootstrapTokenRevokeIsConflict(t *testing.T) {
	s, _ := newTestServer(t)
	const plain = "agl_norevoke_env"
	withBootstrapTokens(t, s, "seats:read+act:"+bootstrapHash(plain))

	req := httptest.NewRequest(http.MethodDelete,
		"/api/v1/tokens/"+store.BootstrapTokenIDPrefix+"seats", nil)
	req.Header.Set("Authorization", "Bearer "+plain)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusConflict {
		t.Fatalf("status %d, want 409 — body=%s", w.Code, w.Body.String())
	}
	// The message must name the form actually in use. This store is configured
	// inline, so it should point at the env var AND say a restart is needed --
	// telling a file-configured deployment to restart would be the opposite of
	// what the file form exists for.
	body := w.Body.String()
	if !strings.Contains(body, "AGENTLOOP_BOOTSTRAP_TOKENS") {
		t.Errorf("body %q does not say where to remove it", body)
	}
	if !strings.Contains(body, "restart") {
		t.Errorf("body %q does not mention the restart an inline declaration needs", body)
	}
	if strings.Contains(body, "_FILE") {
		t.Errorf("body %q names the file form for an inline declaration", body)
	}
	// Still live.
	check := httptest.NewRequest(http.MethodGet, "/api/v1/loops", nil)
	check.Header.Set("Authorization", "Bearer "+plain)
	cw := httptest.NewRecorder()
	s.ServeHTTP(cw, check)
	if cw.Code != http.StatusOK {
		t.Errorf("token stopped working after a refused revoke: status %d", cw.Code)
	}
}

// A bootstrap token must not become a way to bypass the allowlist that gates
// minting: it is an ordinary principal on POST /api/v1/tokens.
func TestAPIv1BootstrapTokenCanMintOnlyWithAct(t *testing.T) {
	s, _ := newTestServer(t)
	const plain = "agl_readonly_mint"
	withBootstrapTokens(t, s, "seats:read:"+bootstrapHash(plain))

	body := strings.NewReader(`{"name":"child","scopes":["act"]}`)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/tokens", body)
	req.Header.Set("Authorization", "Bearer "+plain)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("a read-only bootstrap token minted a token: status %d, body=%s",
			w.Code, w.Body.String())
	}
}
