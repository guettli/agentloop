package webui

import (
	"context"
	"net/http"

	forges "github.com/git-pkgs/forge"

	"github.com/guettli/agentloop/internal/tracker"
	"github.com/guettli/agentloop/internal/webui/apiv1"
	"github.com/guettli/agentloop/internal/webui/store"
)

// ForgeRepoLister lists the repositories owned by login on the forge at domain,
// authenticating with the caller's decrypted PAT, which credential names for
// the forge-request logs (tracker.WithCredential). nil installs a
// tracker-backed default (defaultForgeRepoLister); tests inject a fake so no
// network is touched. Powers "Browse my repos" in the Add-repo modal (#1095).
type ForgeRepoLister func(ctx context.Context, domain, token, login, credential string) ([]forges.Repository, error)

// defaultForgeRepoLister wraps tracker.ListReposForOwner so production code
// talks to a real forge. Installed by New when Config.ListForgeRepos is nil.
func defaultForgeRepoLister(ctx context.Context, domain, token, login, credential string) ([]forges.Repository, error) {
	return tracker.ListReposForOwner(ctx, domain, token, login, tracker.WithCredential(credential))
}

// ListMyForgeRepos lists the repositories owned by the caller's connected forge
// login, most-recently-updated first, for the Add-repo "Browse my repos"
// picker. It requires a connected forge identity: without one it returns 409
// forge-not-connected so the SPA hides the button and keeps the manual add flow
// working (issue #1095).
func (h *apiHandler) ListMyForgeRepos(w http.ResponseWriter, r *http.Request) {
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
	fi, ok, err := h.s.cfg.Store.GetForgeIdentity(username)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !ok {
		writeJSONErrorCode(w, http.StatusConflict,
			"connect a forge account to browse your repos", codeForgeNotConnected)
		return
	}
	token, err := store.DecryptToken(h.s.cfg.TokenEncKey, fi.TokenEnc)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError,
			"stored forge token could not be decrypted; reconnect your forge account")
		return
	}
	repos, err := h.s.cfg.ListForgeRepos(r.Context(), fi.Domain, token, fi.Login, personalCredential(fi))
	if err != nil {
		writeJSONError(w, http.StatusBadGateway,
			"could not list repositories from the forge as "+personalCredential(fi)+": "+err.Error())
		return
	}
	out := apiv1.ForgeReposView{
		ForgeBase: fi.Domain,
		Repos:     make([]apiv1.ForgeRepoSummary, 0, len(repos)),
	}
	for i := range repos {
		out.Repos = append(out.Repos, toAPIForgeRepoSummary(repos[i]))
	}
	writeJSON(w, http.StatusOK, out)
}

// toAPIForgeRepoSummary projects a forge.Repository onto the trimmed DTO the
// Add-repo picker needs. RepoURL uses the HTML URL — the same web-page shape an
// operator would paste into the Repo URL field, which the form then derives the
// name and known-usernames from.
func toAPIForgeRepoSummary(r forges.Repository) apiv1.ForgeRepoSummary {
	v := apiv1.ForgeRepoSummary{
		Owner:    r.Owner,
		Name:     r.Name,
		FullName: r.FullName,
		RepoURL:  r.HTMLURL,
		HtmlURL:  r.HTMLURL,
		Private:  r.Private,
		Fork:     r.Fork,
		Archived: r.Archived,
	}
	if r.Description != "" {
		d := r.Description
		v.Description = &d
	}
	if !r.UpdatedAt.IsZero() {
		u := r.UpdatedAt
		v.UpdatedAt = &u
	}
	return v
}
