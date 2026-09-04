package main

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/guettli/agentloop/internal/alert"
	"github.com/guettli/agentloop/internal/configdb"
	"github.com/guettli/agentloop/internal/loop"
	"github.com/guettli/agentloop/internal/metrics"
	"github.com/guettli/agentloop/internal/redact"
	"github.com/guettli/agentloop/internal/tracker"
)

// newAlertReceiver returns the webui OnAlert callback: it ingests a parsed
// Alertmanager delivery for a loop that has opted into the SRE receiver (issue
// #1166). Modeled on newRepoOnboarder — it builds a one-shot tracker bound to
// the loop's RepoURL (the GitOps repo) and runs synchronous forge writes during
// the HTTP request, then wakes the loop so the sre agent starts promptly.
//
// The flow:
//
//  1. Load the loop's config from the store.
//  2. Resolve the sre prompt's input label; a loop without an sre prompt cannot
//     consume alert issues, so that is a hard error surfaced to the caller (the
//     receiver returns 502).
//  3. Deduplicate the firing group onto a single loop/sre issue via
//     alert.Ingest (the traditional summarizer renders a new one).
//  4. Wake the loop on the resulting issue so the tick picks it up within
//     seconds rather than on the next periodic sweep.
//
// The gate (Config.SREAlertsEnabled) and authentication are enforced by the
// webui handler before this runs; a firing/resolved split and title-based
// dedup live in internal/alert. reg is the shared metrics registry the built
// tracker reports into; wakeIssue records a per-issue wake hint and queues a
// prioritised tick.
func newAlertReceiver(store *configdb.Store, reg *metrics.Registry, wakeIssue func(loopName string, issue int)) func(context.Context, string, *alert.Notification) error {
	return func(ctx context.Context, name string, n *alert.Notification) error {
		repo, err := store.LoadOne(ctx, name)
		if err != nil {
			return fmt.Errorf("load loop %q: %w", name, err)
		}
		inputLabel := loop.SREInputLabelFor(repo)
		if inputLabel == "" {
			return fmt.Errorf("loop %q has no sre prompt to consume alert issues", name)
		}
		opts := []tracker.Option{tracker.WithLoopName(repo.Name)}
		if reg != nil {
			opts = append(opts, tracker.WithObserver(reg))
		}
		tr, err := tracker.New(ctx, repo.Config.RepoURL, opts...)
		if err != nil {
			return fmt.Errorf("bind tracker to %s: %w", redact.URLCredentials(repo.Config.RepoURL), err)
		}
		number, created, err := alert.Ingest(ctx, tr, n, inputLabel, nil)
		if err != nil {
			return err
		}
		slog.InfoContext(ctx, "sre alert ingested",
			"component", "daemon", "loop", name,
			"alert", n.AlertName(), "issue", number, "created", created)
		if number > 0 && wakeIssue != nil {
			wakeIssue(name, number)
		}
		return nil
	}
}
