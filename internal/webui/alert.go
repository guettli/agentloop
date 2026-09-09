package webui

import (
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"strings"

	"github.com/guettli/agentloop/internal/alert"
)

// handleAlert receives a Prometheus Alertmanager webhook delivery for the loop
// named in the path and turns a firing group into a loop/sre issue (issue
// #1166). The handler:
//
//  1. Refuses when no OnAlert callback is wired (read-only serve): HTTP 503.
//  2. Resolves the loop from the URL path; unknown loop is 404.
//  3. Refuses when the loop has not opted into the SRE receiver
//     (Config.SREAlertsEnabled): HTTP 503.
//  4. Authenticates the delivery with the loop's shared secret (its
//     WebhookSecret, else the daemon-wide DefaultWebhookSecret), expected in an
//     `Authorization: Bearer <secret>` header — the credentials Alertmanager's
//     http_config.authorization sends. Missing secret config is 401; a bad or
//     missing token is 401.
//  5. Parses the Alertmanager payload (capped like the forge webhook body); a
//     malformed payload is 400.
//  6. Hands the parsed notification to OnAlert, which deduplicates and creates
//     the issue and wakes the loop, then responds 202. An ingest error is 502.
//
// Unlike handleWebhook, step 6 runs synchronously and may block on forge calls
// (it mirrors the RepoOnboarder path), so the 202 means the issue write ran.
func (s *Server) handleAlert(w http.ResponseWriter, r *http.Request) {
	if s.cfg.OnAlert == nil {
		s.cfg.Metrics.IncAlertRejected("disabled")
		http.Error(w, "SRE alert receiver is disabled", http.StatusServiceUnavailable)
		return
	}
	name := r.PathValue("loop")
	l, err := s.cfg.Data.FindRepo(name)
	if errors.Is(err, fs.ErrNotExist) {
		s.cfg.Metrics.IncAlertRejected("unknown_loop")
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.cfg.Metrics.IncAlertRejected("unknown_loop")
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if l.Config == nil || !l.Config.SREAlertsEnabled {
		s.cfg.Metrics.IncAlertRejected("not_enabled")
		http.Error(w, "SRE alerts are not enabled for this loop", http.StatusServiceUnavailable)
		return
	}

	secret := l.Config.WebhookSecret
	if secret == "" {
		secret = s.cfg.DefaultWebhookSecret
	}
	if secret == "" {
		s.cfg.Metrics.IncAlertRejected("no_secret")
		http.Error(w, "webhookSecret is not configured for this loop", http.StatusUnauthorized)
		return
	}
	if !bearerTokenMatches(r, secret) {
		s.cfg.Metrics.IncAlertRejected("bad_token")
		slog.WarnContext(r.Context(), "alert delivery rejected: bad or missing bearer token",
			"component", "webui", "loop", name)
		http.Error(w, "authorization failed", http.StatusUnauthorized)
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, maxWebhookBody+1))
	if err != nil {
		s.cfg.Metrics.IncAlertRejected("bad_body")
		http.Error(w, "read body: "+err.Error(), http.StatusBadRequest)
		return
	}
	if len(body) > maxWebhookBody {
		s.cfg.Metrics.IncAlertRejected("too_large")
		http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
		return
	}

	n, err := alert.Parse(body)
	if err != nil {
		s.cfg.Metrics.IncAlertRejected("bad_payload")
		http.Error(w, "parse alert payload: "+err.Error(), http.StatusBadRequest)
		return
	}

	status := alert.StatusFiring
	if !n.Firing() {
		status = alert.StatusResolved
	}
	s.cfg.Metrics.IncAlertReceived(name, status)

	if err := s.cfg.OnAlert(r.Context(), name, n); err != nil {
		s.cfg.Metrics.IncAlertRejected("ingest_error")
		slog.ErrorContext(r.Context(), "alert ingest failed", "component", "webui", "loop", name, "err", err)
		http.Error(w, "ingest alert: "+err.Error(), http.StatusBadGateway)
		return
	}

	w.WriteHeader(http.StatusAccepted)
	_, _ = fmt.Fprintln(w, "alert accepted")
}

// bearerTokenMatches reports whether the request carries an
// `Authorization: Bearer <secret>` header matching secret, using a
// constant-time compare so a mismatch does not leak length via timing. The
// scheme prefix is matched case-insensitively (RFC 7235 allows it) and the raw
// header value is also accepted as a fallback for Alertmanager configs that set
// a bare credential.
func bearerTokenMatches(r *http.Request, secret string) bool {
	h := strings.TrimSpace(r.Header.Get("Authorization"))
	if h == "" {
		return false
	}
	token := h
	if len(h) >= 7 && strings.EqualFold(h[:7], "Bearer ") {
		token = strings.TrimSpace(h[7:])
	}
	return subtle.ConstantTimeCompare([]byte(token), []byte(secret)) == 1
}
