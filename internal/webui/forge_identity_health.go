package webui

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	forges "github.com/git-pkgs/forge"
	gogithub "github.com/google/go-github/v82/github"

	"github.com/guettli/agentloop/internal/forgeauth"
	"github.com/guettli/agentloop/internal/tracker"
	"github.com/guettli/agentloop/internal/webui/store"
)

// The Web UI acts on issues with the caller's own forge PAT, not the daemon's
// shared token (see forgeClientFor). That personal PAT can be revoked or expire
// while the shared one is healthy, and the only symptom used to be a raw
// "401 Bad credentials" on the next comment, under a banner that talked about
// the shared token. The helpers here track the personal PAT's health on its
// ForgeIdentity record so GET /api/v1/forge-auth can warn about it too.

// personalTokenReverifyInterval throttles the re-verification of the caller's
// PAT that GET /api/v1/forge-auth performs. The SPA polls that endpoint every
// 30s per tab; one current-user call per hour per user is enough to notice a
// revoked token before the user next tries to act.
const personalTokenReverifyInterval = time.Hour

// personalTokenReverifyTimeout bounds the re-verification so a hung forge does
// not stall the status poll.
const personalTokenReverifyTimeout = 5 * time.Second

// isForgeAuthRejected reports whether err is the forge answering 401 for the
// PAT. On GitHub the per-user client surfaces that as go-github's
// ErrorResponse ("POST …: 401 Bad credentials"); tracker's own probes wrap it
// as an auth failure, and the forge library builds HTTPError for a few
// endpoints. Gitea and GitLab return their SDKs' own error types, which are
// not matched here: for those identities the hourly re-verify in
// personalForgeAuth is what flags a revoked PAT.
func isForgeAuthRejected(err error) bool {
	if err == nil {
		return false
	}
	if ok, _ := tracker.IsAuthFailure(err); ok {
		return true
	}
	var ghErr *gogithub.ErrorResponse
	if errors.As(err, &ghErr) && ghErr.Response != nil {
		return ghErr.Response.StatusCode == http.StatusUnauthorized
	}
	var httpErr *forges.HTTPError
	if errors.As(err, &httpErr) {
		return httpErr.StatusCode == http.StatusUnauthorized
	}
	return false
}

// updateIdentity applies fn to fi's stored record atomically, skipping it when
// the identity was reconnected or disconnected since fi was read.
func (s *Server) updateIdentity(fi *store.ForgeIdentity, what string, fn func(*store.ForgeIdentity)) {
	if _, err := s.cfg.Store.UpdateForgeIdentity(fi.Username, fi.TokenEnc, fn); err != nil {
		slog.Error(what, "component", "webui", "user", fi.Username, "err", err)
	}
}

// rejectionRecordingActor wraps the per-user ForgeActor and records the
// outcome on the identity, so every action handler feeds the banner without
// each one checking the error itself: a 401 sets RejectedAt, a successful
// forge call clears it. Only real forge calls go through here; read-only
// endpoints that merely build the client (chat) leave the state alone.
type rejectionRecordingActor struct {
	ForgeActor
	s        *Server
	identity *store.ForgeIdentity
}

func (a *rejectionRecordingActor) note(err error) error {
	if err == nil {
		if !a.identity.RejectedAt.IsZero() {
			a.s.updateIdentity(a.identity, "clear forge identity rejection", func(fi *store.ForgeIdentity) {
				fi.RejectedAt = time.Time{}
			})
		}
		return nil
	}
	if isForgeAuthRejected(err) {
		now := a.s.now()
		a.s.updateIdentity(a.identity, "record rejected forge identity", func(fi *store.ForgeIdentity) {
			fi.RejectedAt = now
		})
	}
	return err
}

func (a *rejectionRecordingActor) GetIssue(ctx context.Context, number int) (forges.Issue, error) {
	issue, err := a.ForgeActor.GetIssue(ctx, number)
	return issue, a.note(err)
}

func (a *rejectionRecordingActor) SetLabels(ctx context.Context, number int, labels []string) error {
	return a.note(a.ForgeActor.SetLabels(ctx, number, labels))
}

func (a *rejectionRecordingActor) CreateComment(ctx context.Context, number int, body string) error {
	return a.note(a.ForgeActor.CreateComment(ctx, number, body))
}

func (a *rejectionRecordingActor) CreateIssue(ctx context.Context, title, body string, labels []string) (forges.Issue, error) {
	issue, err := a.ForgeActor.CreateIssue(ctx, title, body, labels)
	return issue, a.note(err)
}

func (a *rejectionRecordingActor) MergePR(ctx context.Context, number int, method, sha string) error {
	return a.note(a.ForgeActor.MergePR(ctx, number, method, sha))
}

func (a *rejectionRecordingActor) CloseIssue(ctx context.Context, number int) error {
	return a.note(a.ForgeActor.CloseIssue(ctx, number))
}

func (a *rejectionRecordingActor) ClosePR(ctx context.Context, number int) error {
	return a.note(a.ForgeActor.ClosePR(ctx, number))
}

func (a *rejectionRecordingActor) ReopenIssue(ctx context.Context, number int) error {
	return a.note(a.ForgeActor.ReopenIssue(ctx, number))
}

// personalForgeAuthStatus is the caller's own PAT health inside the
// GET /api/v1/forge-auth body.
type personalForgeAuthStatus struct {
	// Login and Domain name the connected identity ("guettli" on "github.com").
	Login  string `json:"login"`
	Domain string `json:"domain"`

	// Rejected is true when the forge answered 401 for the PAT on the last
	// verification or mutation, or the stored PAT can no longer be decrypted.
	// Every Web UI action fails until the user reconnects.
	Rejected bool `json:"rejected"`

	// RejectedAt is when that 401 was observed, RFC3339 UTC. Set with Rejected.
	RejectedAt string `json:"rejectedAt,omitempty"`

	// ExpiresAt is the PAT's expiry, RFC3339 UTC, when the forge reported one.
	ExpiresAt string `json:"expiresAt,omitempty"`

	// Expired is true when ExpiresAt is in the past.
	Expired bool `json:"expired"`

	// ExpiringSoon is true when the PAT has not expired but ExpiresAt falls
	// inside forgeTokenExpiringSoonWindow.
	ExpiringSoon bool `json:"expiringSoon"`

	// DaysUntilExpiry is the whole number of days left, rounded down. Only set
	// when ExpiringSoon is true.
	DaysUntilExpiry int `json:"daysUntilExpiry,omitempty"`
}

// personalForgeAuth loads the caller's forge identity, re-verifies its PAT
// when the last check is older than personalTokenReverifyInterval, and
// summarises its health. It returns nil when the request carries no
// authenticated user (session cookie or API token), identities are not
// enabled, or no identity is connected.
func (s *Server) personalForgeAuth(r *http.Request) *personalForgeAuthStatus {
	username, ok := s.authenticatedUser(r)
	if !ok {
		return nil
	}
	if len(s.cfg.TokenEncKey) == 0 {
		return nil
	}
	fi, ok, err := s.cfg.Store.GetForgeIdentity(username)
	if err != nil {
		slog.Error("load forge identity", "component", "webui", "user", username, "err", err)
		return nil
	}
	if !ok {
		return nil
	}
	now := s.now()
	if now.Sub(fi.LastVerifiedAt) >= personalTokenReverifyInterval {
		s.reverifyIdentity(r.Context(), fi, now)
	}

	out := &personalForgeAuthStatus{Login: fi.Login, Domain: fi.Domain}
	if !fi.RejectedAt.IsZero() {
		out.Rejected = true
		out.RejectedAt = fi.RejectedAt.UTC().Format(time.RFC3339)
	}
	if fi.ExpiresAt.IsZero() {
		return out
	}
	out.ExpiresAt = fi.ExpiresAt.UTC().Format(time.RFC3339)
	remaining := fi.ExpiresAt.Sub(now)
	if remaining <= 0 {
		out.Expired = true
		return out
	}
	if remaining < forgeTokenExpiringSoonWindow {
		out.ExpiringSoon = true
		out.DaysUntilExpiry = int(remaining / (24 * time.Hour))
	}
	return out
}

// reverifyIdentity re-runs the current-user check for fi's PAT and persists
// the outcome: a success refreshes LastVerifiedAt and ExpiresAt and clears
// RejectedAt, a 401 sets RejectedAt. A 403 (possibly a rate limit) or a
// transient failure (forge down, timeout) changes nothing, so a later poll
// retries. A PAT that no longer decrypts (encryption key rotated) is marked
// rejected once, so the banner asks for a reconnect instead of every poll
// logging the same error. fi is updated in place to match what was stored.
func (s *Server) reverifyIdentity(ctx context.Context, fi *store.ForgeIdentity, now time.Time) {
	token, err := store.DecryptToken(s.cfg.TokenEncKey, fi.TokenEnc)
	if err != nil {
		slog.Error("decrypt forge identity token", "component", "webui", "user", fi.Username, "err", err)
		s.markReverified(fi, func(stored *store.ForgeIdentity) {
			stored.LastVerifiedAt = now
			stored.RejectedAt = now
		})
		return
	}
	ctx, cancel := context.WithTimeout(ctx, personalTokenReverifyTimeout)
	defer cancel()
	id, err := s.cfg.ForgeVerifier.Verify(ctx, fi.Provider, fi.Domain, token)
	if errors.Is(err, forgeauth.ErrUnauthorized) {
		s.markReverified(fi, func(stored *store.ForgeIdentity) {
			stored.LastVerifiedAt = now
			stored.RejectedAt = now
		})
		return
	}
	if err != nil {
		slog.Warn("re-verify forge identity", "component", "webui", "user", fi.Username, "err", err)
		return
	}
	s.markReverified(fi, func(stored *store.ForgeIdentity) {
		stored.LastVerifiedAt = now
		stored.ExpiresAt = id.ExpiresAt
		stored.RejectedAt = time.Time{}
	})
}

// markReverified stores a re-verification outcome atomically and mirrors it
// onto fi for the response being built.
func (s *Server) markReverified(fi *store.ForgeIdentity, fn func(*store.ForgeIdentity)) {
	s.updateIdentity(fi, "store re-verified forge identity", fn)
	fn(fi)
}
