package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/loop"
	"github.com/guettli/agentloop/internal/metrics"
	"github.com/guettli/agentloop/internal/redact"
	"github.com/guettli/agentloop/internal/tracker"
	"github.com/guettli/agentloop/internal/webui"
)

// newRepoOnboarder returns a webui.RepoOnboarder that runs the "new repo"
// setup inline for a row freshly persisted by POST /api/v1/repos (issue #700):
//
//  1. probe the bot's write access to the repo — the most common failure, and
//     the one that historically surfaced as the misleading "ensure labels: not
//     found" once per tick;
//  2. ensure the loop/* labels exist so the tick engine's label state machine
//     has something to move between;
//  3. install (or update) the forge webhook so deliveries wake the tick loop.
//
// The steps are ordered so an operator sees the *actionable* error first: a
// missing write grant is checked before the label / webhook writes fail with
// their own generic 404s, matching the tick engine's own preflight order (see
// internal/loop.Runner.RunOnce). Success is idempotent so the daemon's next
// tick may safely re-run every step.
//
// When the bot lacks write access AND the caller carries a forge PAT of their
// own, the onboarder attempts to invite the bot as a collaborator using the
// user's token and accept the invitation with the bot's token before failing
// (issue #883). A user who is a repo owner / admin can then onboard a brand
// new repo without a manual "add collaborator" click first; a user who is
// not admin sees the invite step fail and falls through to the same
// actionable "add me as a collaborator with write" error the check produced
// before this behaviour existed.
//
// webhookBaseURL / webhookSecret carry the daemon-wide auto-install
// configuration; when either is empty the webhook install step is skipped with
// a logged reason — the row is still created and the deliveries just stay
// disabled until the operator wires the secret / base URL, matching the
// ensureWebhookInstalled (mirrors.go) behaviour at boot. reg is the shared metrics
// registry the built tracker reports into.
func newRepoOnboarder(webhookBaseURL, webhookSecret string, reg *metrics.Registry) webui.RepoOnboarder {
	return func(ctx context.Context, repo *config.Repo, userToken string) error {
		opts := []tracker.Option{tracker.WithLoopName(repo.Name)}
		// tracker.WithObserver stores the argument as a forgeapi.Observer
		// interface; passing a typed-nil *metrics.Registry would give the
		// tracker a non-nil interface holding a nil pointer, so guard on the
		// concrete pointer here rather than inside WithObserver.
		if reg != nil {
			opts = append(opts, tracker.WithObserver(reg))
		}
		tr, err := tracker.New(ctx, repo.Config.RepoURL, opts...)
		if err != nil {
			return fmt.Errorf("bind tracker to %s: %w", redact.URLCredentials(repo.Config.RepoURL), err)
		}
		if err := tr.CheckRepoWriteAccess(ctx); err != nil {
			if userToken == "" || !errors.Is(err, tracker.ErrNoWriteAccess) {
				return err
			}
			if invErr := tr.InviteBotAsCollaborator(ctx, userToken); invErr != nil {
				// Surface both errors: the operator sees why the invite failed
				// (usually: their own token isn't admin on the repo) alongside
				// the original bot-lacks-write message, so the fix path is
				// unambiguous. errors.Join preserves errors.Is on both legs.
				return errors.Join(err,
					fmt.Errorf("auto-invite via the connected user token also failed: %w", invErr))
			}
			slog.InfoContext(ctx, "invited bot as collaborator via connected user token",
				"component", "daemon", "repo", repo.Name,
				"repo_url", redact.URLCredentials(repo.Config.RepoURL))
			if err := tr.CheckRepoWriteAccess(ctx); err != nil {
				return err
			}
		}
		if err := loop.EnsureLabels(ctx, tr, repo); err != nil {
			return fmt.Errorf("ensure labels: %w", err)
		}
		return ensureWebhookForRepo(ctx, repo, webhookBaseURL, webhookSecret)
	}
}

// newRepoOffboarder returns a webui.RepoOffboarder that runs the "remove repo"
// cleanup inline for a row DELETE'd via /api/v1/repos/{name} (issue #706): a
// best-effort forge-webhook uninstall so deliveries stop hitting the daemon
// with a 404 loop-name after the row is gone.
//
// The offboarder is intentionally narrow — the loop's mirror/runtime data on
// the PV is left in place as a harmless orphan (a separate prune can reclaim
// it), and the loop/* labels stay on the forge (they are cheap and the same
// tick engine may onboard the repo again). Errors are logged by the webui
// layer and never fail the delete: an operator whose forge token has already
// been revoked must still be able to decommission the row.
//
// webhookBaseURL / webhookSecret carry the daemon-wide auto-install
// configuration; when either is empty the offboarder skips the uninstall with
// a logged reason — matching newRepoOnboarder's install-skip branch.
func newRepoOffboarder(webhookBaseURL, webhookSecret string) webui.RepoOffboarder {
	return func(ctx context.Context, repo *config.Repo) error {
		if webhookBaseURL == "" || webhookSecret == "" {
			slog.WarnContext(ctx, "skipping webhook uninstall: no webhook-base-url or webhook secret configured",
				"component", "daemon", "repo", repo.Name)
			return nil
		}
		delivery := webhookBaseURL + "/webhooks/" + repo.Name
		if err := tracker.RemoveWebhook(ctx, repo.Config.RepoURL, delivery); err != nil {
			return fmt.Errorf("remove webhook %s -> %s: %w",
				redact.URLCredentials(repo.Config.RepoURL), redact.URLCredentials(delivery), err)
		}
		slog.InfoContext(ctx, "webhook removed", "component", "daemon", "repo", repo.Name,
			"repo_url", redact.URLCredentials(repo.Config.RepoURL), "delivery", redact.URLCredentials(delivery))
		return nil
	}
}

// ensureWebhookForRepo installs the forge webhook for repo when the daemon has
// an auto-install secret + base URL configured. An unset secret or base URL is
// non-fatal: the row is created without a hook, deliveries stay disabled, and
// a log line explains what the operator needs to set. Matches the
// ensureWebhookInstalled (mirrors.go) disabled-branch behaviour so the CLI setup
// and the inline "add repo" setup describe the same footgun the same way.
func ensureWebhookForRepo(ctx context.Context, repo *config.Repo, webhookBaseURL, webhookSecret string) error {
	if webhookBaseURL == "" || webhookSecret == "" {
		switch {
		case webhookBaseURL == "" && webhookSecret == "":
			slog.WarnContext(ctx, "skipping webhook install: AGENTLOOP_WEBHOOK_SECRET unset and no webhook-base-url configured on the daemon",
				"component", "daemon", "repo", repo.Name)
		case webhookSecret == "":
			slog.WarnContext(ctx, "skipping webhook install: AGENTLOOP_WEBHOOK_SECRET unset on the daemon",
				"component", "daemon", "repo", repo.Name)
		default:
			slog.WarnContext(ctx, "skipping webhook install: no webhook-base-url configured on the daemon",
				"component", "daemon", "repo", repo.Name)
		}
		return nil
	}
	secret := webhookSecret
	if repo.Config.WebhookSecret != "" {
		secret = repo.Config.WebhookSecret
	}
	delivery := webhookBaseURL + "/webhooks/" + repo.Name
	if err := tracker.EnsureWebhook(ctx, repo.Config.RepoURL, delivery, secret, repo.Config.RepoTriggeredJobs); err != nil {
		return fmt.Errorf("install webhook %s -> %s: %w",
			redact.URLCredentials(repo.Config.RepoURL), redact.URLCredentials(delivery), err)
	}
	slog.InfoContext(ctx, "webhook installed", "component", "daemon", "repo", repo.Name,
		"repo_url", redact.URLCredentials(repo.Config.RepoURL), "delivery", redact.URLCredentials(delivery))
	return nil
}
