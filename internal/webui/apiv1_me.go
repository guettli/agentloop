package webui

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/guettli/agentloop/internal/forgeauth"
	"github.com/guettli/agentloop/internal/webui/apiv1"
	"github.com/guettli/agentloop/internal/webui/store"
)

// ForgeVerifier resolves a forge Personal Access Token to the login it
// authenticates as. The default is *forgeauth.Verifier; tests inject a fake so
// no network is touched.
type ForgeVerifier interface {
	Verify(ctx context.Context, provider, domain, token string) (*forgeauth.Identity, error)
}

// GetMe returns the authenticated principal and, if connected, its forge
// identity. The PAT itself is never included — only the resolved login and
// metadata.
func (h *apiHandler) GetMe(w http.ResponseWriter, r *http.Request) {
	username, ok := h.authenticatedUser(r)
	if !ok {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	out := apiv1.MeView{AgentloopUser: username}
	fi, ok, err := h.s.cfg.Store.GetForgeIdentity(username)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if ok {
		v := toAPIForgeIdentityView(fi)
		out.Forge = &v
	}
	writeJSON(w, http.StatusOK, out)
}

// ConnectForge verifies a PAT against the forge's current-user endpoint,
// records the resolved login and stores the token encrypted.
func (h *apiHandler) ConnectForge(w http.ResponseWriter, r *http.Request) {
	username, ok := h.authenticatedUser(r)
	if !ok {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if len(h.s.cfg.TokenEncKey) == 0 {
		writeJSONError(w, http.StatusBadRequest,
			"forge identities are not enabled on this server (AGENTLOOP_TOKEN_ENC_KEY is unset) — see /docs/web-ui#forge-identities")
		return
	}
	var body apiv1.ForgeConnectRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	provider := string(body.Provider)
	domain := strings.TrimSpace(body.Domain)
	token := strings.TrimSpace(body.Token)
	if domain == "" || token == "" {
		writeJSONError(w, http.StatusBadRequest, "provider, domain and token are required")
		return
	}

	id, err := h.s.cfg.ForgeVerifier.Verify(r.Context(), provider, domain, token)
	if errors.Is(err, forgeauth.ErrInvalidToken) {
		writeJSONError(w, http.StatusBadRequest, "the forge rejected the token; check it has not expired and carries repo scope")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	enc, err := store.EncryptToken(h.s.cfg.TokenEncKey, token)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	now := h.s.now()
	fi := &store.ForgeIdentity{
		Username:       username,
		Provider:       provider,
		Domain:         domain,
		Login:          id.Login,
		TokenEnc:       enc,
		Scopes:         id.Scopes,
		AddedAt:        now,
		LastVerifiedAt: now,
		ExpiresAt:      id.ExpiresAt,
	}
	if err := h.s.cfg.Store.PutForgeIdentity(fi); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, toAPIForgeIdentityView(fi))
}

// DisconnectForge wipes the caller's stored forge identity. A missing identity
// is treated as success (idempotent disconnect).
func (h *apiHandler) DisconnectForge(w http.ResponseWriter, r *http.Request) {
	username, ok := h.authenticatedUser(r)
	if !ok {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if err := h.s.cfg.Store.DeleteForgeIdentity(username); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func toAPIForgeIdentityView(fi *store.ForgeIdentity) apiv1.ForgeIdentityView {
	v := apiv1.ForgeIdentityView{
		Provider:       apiv1.ForgeProvider(fi.Provider),
		Domain:         fi.Domain,
		Login:          fi.Login,
		AddedAt:        fi.AddedAt,
		LastVerifiedAt: fi.LastVerifiedAt,
	}
	if len(fi.Scopes) > 0 {
		scopes := append([]string(nil), fi.Scopes...)
		v.Scopes = &scopes
	}
	if !fi.LastUsedAt.IsZero() {
		used := fi.LastUsedAt
		v.LastUsedAt = &used
	}
	return v
}
