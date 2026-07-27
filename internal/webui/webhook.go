package webui

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"strings"

	forges "github.com/git-pkgs/forge"

	"github.com/guettli/agentloop/internal/webhook"
)

// maxWebhookBody caps how many bytes the webhook handler reads from a forge
// delivery. GitHub's own ceiling is 25 MB, but agentloop only consumes
// headers + a couple of top-level JSON fields, so 1 MiB is plenty.
const maxWebhookBody = 1 << 20

// handleWebhook receives a forge-delivered webhook for the loop named in the
// path. The handler:
//
//  1. Refuses delivery when no OnWebhook wake callback is configured (read-only
//     `agentloop serve` returns 503).
//  2. Looks up the loop; 404 on unknown.
//  3. Reads the raw body (capped) and verifies the HMAC signature against the
//     loop's webhookSecret; 401 on mismatch or when no secret is configured.
//  4. Classifies the event from the provider's event header. A ping responds
//     200 without waking, an irrelevant event responds 204.
//  5. Optionally checks the payload's repository identifier against the loop's
//     configured RepoURL (best-effort: events without a repository field still
//     wake the loop).
//  6. Wakes the tick loop via OnWebhook and responds 202.
func (s *Server) handleWebhook(w http.ResponseWriter, r *http.Request) {
	if s.cfg.OnWebhook == nil {
		s.cfg.Metrics.IncWebhookRejected("disabled")
		http.Error(w, "webhook receipt is disabled", http.StatusServiceUnavailable)
		return
	}
	name := r.PathValue("loop")
	l, err := s.cfg.Data.FindRepo(name)
	if errors.Is(err, fs.ErrNotExist) {
		s.cfg.Metrics.IncWebhookRejected("unknown_loop")
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.cfg.Metrics.IncWebhookRejected("unknown_loop")
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	// Effective secret: the loop's own webhookSecret, else the daemon-wide
	// default (what auto-installed hooks are signed with).
	secret := l.Config.WebhookSecret
	if secret == "" {
		secret = s.cfg.DefaultWebhookSecret
	}
	if secret == "" {
		// Refuse to fire on an unauthenticated POST. The operator must set a
		// webhookSecret before the endpoint becomes useful.
		s.cfg.Metrics.IncWebhookRejected("no_secret")
		http.Error(w, "webhookSecret is not configured for this loop", http.StatusUnauthorized)
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, maxWebhookBody+1))
	if err != nil {
		s.cfg.Metrics.IncWebhookRejected("bad_body")
		http.Error(w, "read body: "+err.Error(), http.StatusBadRequest)
		return
	}
	if len(body) > maxWebhookBody {
		s.cfg.Metrics.IncWebhookRejected("too_large")
		http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
		return
	}

	ev := webhook.Detect(r)
	if ev.Provider == webhook.ProviderUnknown {
		s.cfg.Metrics.IncWebhookRejected("unknown_provider")
		http.Error(w, "unrecognised forge: missing X-GitHub-Event / X-Gitea-Event / X-Gitlab-Event header", http.StatusBadRequest)
		return
	}

	if err := webhook.Verify(ev.Provider, secret, body, r); err != nil {
		// Log just the cause; never echo the signature header back to the
		// caller. Both ErrNoSignature and ErrBadSignature surface as 401.
		s.cfg.Metrics.IncWebhookRejected("bad_signature")
		slog.ErrorContext(r.Context(), "webhook signature verification failed", "component", "webui", "loop", name, "err", err)
		http.Error(w, "signature verification failed", http.StatusUnauthorized)
		return
	}

	// Verified: count the delivery by event before the ping/relevance branches
	// so the series reflects everything actually arriving (a flat series = a
	// silent delivery outage).
	s.cfg.Metrics.IncWebhookReceived(name, ev.Name)

	// A correctly-signed delivery is proof that the hook exists, points here
	// and carries a secret we accept — stronger evidence than the auto-install
	// attempt the wired status is otherwise derived from (issue #964). Recorded
	// before the ping/relevance branches for the same reason the metric is.
	if s.cfg.OnWebhookVerified != nil {
		s.cfg.OnWebhookVerified(name)
	}

	if ev.Name == webhook.EventPing {
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintln(w, "pong")
		return
	}
	if !ev.Relevant {
		// e.g. push, fork, watch — not actionable for the label state machine.
		w.WriteHeader(http.StatusNoContent)
		return
	}

	// Best-effort cross-check that the delivery's repository matches the loop's
	// configured RepoURL. An event without a repository field (rare; some forge
	// admin events) is accepted: the signature already proved the request came
	// from someone holding the secret, and waking the loop is harmless.
	if repo, err := webhook.RepoFullName(ev.Provider, body); err == nil && repo != "" {
		want, ok := repoFullNameFromURL(l.Config.RepoURL)
		if ok && !strings.EqualFold(want, repo) {
			s.cfg.Metrics.IncWebhookRejected("repo_mismatch")
			http.Error(w, fmt.Sprintf("payload repo %q does not match loop %q (%s)", repo, name, want), http.StatusBadRequest)
			return
		}
	}

	// Mark the affected mirror resource(s) dirty before waking the tick. The
	// handler passes the verified envelope back out; the daemon decodes it and
	// calls MarkDirty (webui itself stays free of forgemirror).
	if s.cfg.OnWebhookDirty != nil {
		s.cfg.OnWebhookDirty(name, ev, body)
	}

	// Record a targeted (loop, issue|PR) wake hint so the resulting tick can
	// short-circuit the per-prompt polls instead of scanning every loop's
	// issues and PRs (issue #556). The daemon decodes the envelope; webui
	// stays free of forgemirror.
	if s.cfg.OnWebhookHint != nil {
		s.cfg.OnWebhookHint(name, ev, body)
	}

	// A freshly-opened issue gets a separate "received" ack hint so the next
	// tick's wait-state sweep visits it first and writes the "received,
	// queued" line at the top of its body before the rest of the label-state-
	// machine pass runs (#591). Wired only when the daemon configured an
	// OnIssueOpened sink — webhook receipt is otherwise just the loop-wide
	// wake below.
	if s.cfg.OnIssueOpened != nil {
		if n, ok := webhook.IssueOpenedNumber(ev, body); ok {
			s.cfg.OnIssueOpened(name, n)
		}
	}

	// Make the issue visible in the loop view immediately, before the next
	// tick has a chance to discover it via ListIssuesByLabel (#552). The
	// webhook payload carries everything the UI row needs (number, title,
	// labels), so the stub lets a freshly-opened ticket appear even when the
	// forge API is rate-limited and the regular discovery path cannot run.
	// EnsureStub is idempotent and never overwrites live state, so a
	// re-delivered webhook does not clobber a tick that has since adopted
	// the issue.
	if info, ok := webhook.IssueWebhook(ev, body); ok {
		if err := s.cfg.Data.EnsureIssueStub(name, info.Number, info.Title, info.Labels, s.now()); err != nil {
			slog.ErrorContext(r.Context(), "ensure issue stub failed", "component", "webui", "loop", name, "issue", info.Number, "err", err)
		}
	}

	s.cfg.OnWebhook(name)
	w.WriteHeader(http.StatusAccepted)
	_, _ = fmt.Fprintln(w, "tick queued")
}

// repoFullNameFromURL extracts the "owner/repo" identifier from a forge repo
// URL. Returns ("", false) when the URL cannot be parsed; the caller then
// skips the repo-match check rather than rejecting the delivery.
func repoFullNameFromURL(repoURL string) (string, bool) {
	_, owner, repo, err := forges.ParseRepoURL(repoURL)
	if err != nil || owner == "" || repo == "" {
		return "", false
	}
	return owner + "/" + repo, true
}
