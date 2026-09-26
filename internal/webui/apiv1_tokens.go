package webui

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"time"

	"github.com/guettli/agentloop/internal/webui/apiv1"
	"github.com/guettli/agentloop/internal/webui/store"
)

// ListTokens returns every persisted API token, newest-first. The plaintext
// is never echoed — only the operator who created the token has ever seen it.
func (h *apiHandler) ListTokens(w http.ResponseWriter, _ *http.Request) {
	tokens, err := h.s.cfg.Store.ListTokens()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := make([]apiv1.TokenView, 0, len(tokens))
	for _, t := range tokens {
		out = append(out, toAPITokenView(t))
	}
	writeJSON(w, http.StatusOK, out)
}

// CreateToken mints a new API token. The plaintext is included in the response
// exactly once — there is no way to recover it afterwards.
func (h *apiHandler) CreateToken(w http.ResponseWriter, r *http.Request) {
	var body apiv1.TokenCreateRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	if body.Name == "" {
		writeJSONError(w, http.StatusBadRequest, "name is required")
		return
	}
	scopes := []string{store.TokenScopeRead}
	if body.Scopes != nil {
		scopes = scopes[:0]
		for _, s := range *body.Scopes {
			scopes = append(scopes, string(s))
		}
	}
	username, _ := h.authenticatedUser(r)
	var expiresAt time.Time
	if body.ExpiresInSeconds != nil && *body.ExpiresInSeconds > 0 {
		expiresAt = h.s.now().Add(time.Duration(*body.ExpiresInSeconds) * time.Second)
	}
	tok, plaintext, err := h.s.cfg.Store.NewToken(username, body.Name, scopes, expiresAt, h.s.now())
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, apiv1.TokenCreated{
		Token:     toAPITokenView(tok),
		Plaintext: plaintext,
	})
}

// RevokeToken deletes the token with the given id. Future requests bearing the
// matching plaintext are indistinguishable from unknown-token rejections.
func (h *apiHandler) RevokeToken(w http.ResponseWriter, _ *http.Request, id string) {
	err := h.s.cfg.Store.DeleteToken(id)
	if errors.Is(err, fs.ErrNotExist) {
		writeJSONError(w, http.StatusNotFound, fmt.Sprintf("no token with id %q", id))
		return
	}
	// 409, not 404: an environment-declared token still exists and still
	// authenticates. Reporting "not found" would tell an operator the credential
	// was gone when it is not.
	if errors.Is(err, store.ErrBootstrapTokenImmutable) {
		writeJSONError(w, http.StatusConflict, err.Error())
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func toAPITokenView(t *store.Token) apiv1.TokenView {
	scopes := make([]apiv1.TokenScope, 0, len(t.Scopes))
	for _, s := range t.Scopes {
		scopes = append(scopes, apiv1.TokenScope(s))
	}
	v := apiv1.TokenView{
		Id:        t.ID,
		Username:  t.Username,
		Name:      t.Name,
		Scopes:    scopes,
		CreatedAt: t.CreatedAt,
	}
	if !t.ExpiresAt.IsZero() {
		exp := t.ExpiresAt
		v.ExpiresAt = &exp
	}
	if !t.LastUsedAt.IsZero() {
		used := t.LastUsedAt
		v.LastUsedAt = &used
	}
	return v
}
