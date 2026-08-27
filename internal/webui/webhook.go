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

	"github.com/guettli/agentloop/internal/config"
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
//     `agentloop serve`): HTTP 503.
//  2. Resolves the loop from the URL path; unknown loop is 404.
//  3. Verifies the provider's signature against the loop's (or the daemon's)
//     secret; missing or bad signature is 401.
//  4. Answers a ping with 200 without waking anything.
//  5. Cross-checks the payload's repository against the loop's RepoURL; a
//     mismatch is 400.
//  6. Routes the event:
//     - a push on a loop with repo-triggered jobs enabled, targeting that
//     loop's head branch, calls OnRepoPush and responds 202. Nothing else
//     fires: a push carries no issue, PR or CI meaning (issue #1224).
//     - any other irrelevant event — including a push on a loop without the
//     feature, or one targeting another branch — responds 204.
//     - a relevant event marks mirrors dirty, records hints, may create an
//     issue stub, then wakes the tick loop via OnWebhook and responds 202.
//
// Note that steps 5 and 6 interleave: the push branch runs the repo-match
// check itself, because it returns before the shared call site below.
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
	// A push is the only signal repo-triggered jobs can act on — they key off
	// file content, which nothing else changes (issue #1224). It is still not
	// relevant to the label state machine, so it takes a separate, narrower
	// path: no mirror dirtying, no issue hints, no issue stub, and a wake that
	// asks the tick to run the repo-trigger scan and nothing else.
	//
	// Gated on the loop's own opt-in, matching the subscription side: a loop
	// without RepoTriggeredJobs never asked the forge for push deliveries, so
	// one arriving is either a hand-configured hook or a leftover from the
	// flag being turned off. Dropping it keeps the #616 quota work intact.
	if ev.Name == webhook.EventPush {
		if !l.Config.RepoTriggeredJobs || s.cfg.OnRepoPush == nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if !s.repoMatches(w, l, ev, body, name) {
			return
		}
		// Only the head branch can change what the scan sees: it resolves the
		// loop's HeadBranch out of the clone cache, and on.branches is matched
		// against that same name. A push to an agent's issue branch, a tag, or
		// a branch deletion therefore cannot produce a different result — and
		// on a busy loop those are most pushes. Waking for them would cost a
		// live BranchHeadSHA call and a clone-cache fetch per tick to find
		// nothing, and would keep the tick worker busy doing it.
		head := l.Config.HeadBranch
		if head == "" {
			head = config.DefaultHeadBranch
		}
		if branch, ok := webhook.PushBranch(body); !ok || branch != head {
			s.cfg.Metrics.IncWebhookRejected("push_other_branch")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		s.cfg.OnRepoPush(name)
		w.WriteHeader(http.StatusAccepted)
		_, _ = fmt.Fprintln(w, "repo-trigger scan queued")
		return
	}
	if !ev.Relevant {
		// e.g. fork, watch — not actionable for the label state machine.
		w.WriteHeader(http.StatusNoContent)
		return
	}

	if !s.repoMatches(w, l, ev, body, name) {
		return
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

// repoMatches is the best-effort cross-check that the delivery's repository
// matches the loop's configured RepoURL. It writes the 400 and returns false
// on a mismatch; the caller returns immediately.
//
// An event without a repository field (rare; some forge admin events) is
// accepted: the signature already proved the request came from someone holding
// the secret, and waking the loop is harmless.
func (s *Server) repoMatches(w http.ResponseWriter, l *config.Repo, ev webhook.Event, body []byte, name string) bool {
	repo, err := webhook.RepoFullName(ev.Provider, body)
	if err != nil || repo == "" {
		return true
	}
	want, ok := repoFullNameFromURL(l.Config.RepoURL)
	if !ok || strings.EqualFold(want, repo) {
		return true
	}
	s.cfg.Metrics.IncWebhookRejected("repo_mismatch")
	http.Error(w, fmt.Sprintf("payload repo %q does not match loop %q (%s)", repo, name, want), http.StatusBadRequest)
	return false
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
