package main

import (
	"context"
	"hash/fnv"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/forgemirror"
	"github.com/guettli/agentloop/internal/loop"
	"github.com/guettli/agentloop/internal/metrics"
	"github.com/guettli/agentloop/internal/redact"
	"github.com/guettli/agentloop/internal/tracker"
	"github.com/guettli/agentloop/internal/webhook"
	"github.com/guettli/agentloop/internal/webui"
)

// forgeMetrics adapts the shared metrics.Registry to forgemirror.Metrics so the
// mirror/Reconciler can emit counters without importing internal/metrics. A nil
// registry makes every method a no-op (the Inc* methods are nil-tolerant). The
// loop name is baked in so every series carries {loop="..."}, which lets a
// multi-loop daemon distinguish which loop's mirror is reconciling on /metrics.
type forgeMetrics struct {
	reg  *metrics.Registry
	loop string
}

func (f forgeMetrics) ReconcileResult(result string) { f.reg.IncForgeReconcile(f.loop, result) }
func (f forgeMetrics) ReconcileStuck()               { f.reg.IncForgeReconcileStuck(f.loop) }
func (f forgeMetrics) DirtyMarked()                  { f.reg.IncForgeDirtyMarked(f.loop) }
func (f forgeMetrics) Resynced(trigger string)       { f.reg.IncForgeResync(f.loop, trigger) }

// mirrorRegistry owns the per-loop forgemirror.Mirror + Reconciler for the
// daemon's process lifetime. The scheduler builds a fresh Runner (and so would
// build a fresh tracker) every tick; the mirror must instead persist across
// ticks (a PV-backed DB plus a long-lived Reconciler goroutine), so it lives
// here and is fetched per tick via trackerFor. See questions.md #1.
type mirrorRegistry struct {
	ctx            context.Context // daemon lifetime; Reconcilers stop when it cancels
	dataDir        string
	recCfg         forgemirror.ReconcilerConfig
	reg            *metrics.Registry // shared registry; per-loop adapters wrap it in build()
	webhookBaseURL string            // public base; hooks installed at <base>/webhooks/<loop>
	webhookSecret  string            // daemon-wide secret; "" disables auto-install

	mu    sync.Mutex
	loops map[string]*loopMirror
}

type loopMirror struct {
	mirror      *forgemirror.Mirror // nil in passthrough (DB unreadable)
	tr          tracker.Tracker     // the Tracker the loop uses (CachedClient or bare client)
	metrics     forgeMetrics        // loop-scoped adapter; emits {loop="<name>"} on every series
	coldOnce    sync.Once
	webhookOnce sync.Once
	// issueLabels/prLabels drive ColdSync and the hourly resync.
	issueLabels []string
	prLabels    []string
	cached      *tracker.CachedClient // nil in passthrough

	// authLoginOnce gates the one-off "resolve the loop's authenticated
	// identity via Tracker.AuthenticatedLogin" so the webhook-driven
	// MarkDirtyFromWebhook can compare sender.login against it without a
	// per-delivery /user round-trip (issue #630). Populated asynchronously
	// on the first trackerFor call from the loop's own PAT — not from
	// Config.BotUsername, which also gates the unrelated mention-answer
	// lane and would silently switch it on if a rate-limit fix keyed off
	// it. The read side takes a snapshot under r.mu and falls through to
	// the normal reconcile when the value has not resolved yet.
	authLoginOnce sync.Once
	authLogin     string

	// webhookOK is true once installWebhookOnce has confirmed delivery is
	// wired (auto-install succeeded). webhookReason carries a short
	// human-readable explanation when delivery is NOT wired: the daemon
	// secret/base URL is unset, the install attempt failed, or the forge
	// type is not supported for auto-install. It is surfaced through the
	// loop runner so input issues can carry a visible warning that they
	// are being discovered by the periodic poll only (issue #540).
	webhookOK     bool
	webhookReason string
}

func newMirrorRegistry(ctx context.Context, dataDir string, reg *metrics.Registry, webhookBaseURL, webhookSecret string) *mirrorRegistry {
	return &mirrorRegistry{
		ctx:            ctx,
		dataDir:        dataDir,
		reg:            reg,
		webhookBaseURL: strings.TrimRight(webhookBaseURL, "/"),
		webhookSecret:  webhookSecret,
		loops:          map[string]*loopMirror{},
	}
}

// trackerFor returns the Tracker the loop should use this tick, building the
// mirror (open DB, start the Reconciler) on first use and running ColdSync once
// before the first read. On any mirror-open error it logs and returns the bare
// live client (passthrough degraded mode).
func (r *mirrorRegistry) trackerFor(ctx context.Context, l *config.Repo) (tracker.Tracker, error) {
	// Fast path: the loop's mirror is already built — avoid tracker.New (which
	// does network forge-type detection) on every tick.
	r.mu.Lock()
	lm, ok := r.loops[l.Name]
	r.mu.Unlock()

	if !ok {
		under, err := tracker.New(ctx, l.Config.RepoURL,
			tracker.WithLoopName(l.Name),
			tracker.WithObserver(r.reg),
		)
		if err != nil {
			return nil, err
		}
		r.mu.Lock()
		// Re-check under the lock: another loop goroutine may have built it
		// while we were constructing `under`.
		if lm, ok = r.loops[l.Name]; !ok {
			lm = r.build(l, under)
			r.loops[l.Name] = lm
		}
		r.mu.Unlock()
	}

	// ColdSync once, outside the lock (it makes network calls). A failure is
	// non-fatal: the mirror fills in on the first reconcile / next hourly resync.
	if lm.cached != nil {
		lm.coldOnce.Do(func() {
			stats, err := lm.mirror.ColdSync(ctx, lm.cached, lm.issueLabels, lm.prLabels)
			lm.metrics.Resynced("startup")
			if err != nil {
				slog.ErrorContext(ctx, "ColdSync failed", "component", "forgemirror", "loop", l.Name, "err", err)
			} else {
				slog.InfoContext(ctx, "ColdSync seeded the mirror", "component", "forgemirror", "loop", l.Name, "issues", stats.IssuesSeen, "prs", stats.PRsSeen)
			}
		})
	}

	// Install the forge webhook once per loop, here rather than at daemon start:
	// this runs on the first tick that actually finds the loop config, so it
	// runs after the config DB has been read. EnsureWebhook is idempotent.
	r.installWebhookOnce(ctx, lm, l)

	// Kick off the one-off "who am I?" fetch for the loop's PAT so the
	// webhook-driven markDirty path can drop reconcile-refetches of changes
	// the loop itself just made (issue #630). Async because a failed /user
	// call must not block the tick, and the webhook path safely falls
	// through until the cached value is populated.
	r.resolveAuthLoginOnce(lm, l.Name)

	return lm.tr, nil
}

// installWebhookOnce registers the loop's forge webhook exactly once per
// process. Non-fatal: the periodic tick + hourly resync keep the loop working
// without a webhook. The install outcome is recorded on lm so the loop runner
// can warn on issues discovered by periodic polling alone (issue #540).
func (r *mirrorRegistry) installWebhookOnce(ctx context.Context, lm *loopMirror, l *config.Repo) {
	if r.webhookSecret == "" || r.webhookBaseURL == "" {
		r.mu.Lock()
		lm.webhookOK = false
		switch {
		case r.webhookSecret == "" && r.webhookBaseURL == "":
			lm.webhookReason = "AGENTLOOP_WEBHOOK_SECRET unset and no webhook-base-url configured on the daemon"
		case r.webhookSecret == "":
			lm.webhookReason = "AGENTLOOP_WEBHOOK_SECRET unset on the daemon"
		default:
			lm.webhookReason = "no webhook-base-url configured on the daemon"
		}
		r.mu.Unlock()
		return
	}
	lm.webhookOnce.Do(func() {
		secret := r.webhookSecret
		if l.Config.WebhookSecret != "" {
			secret = l.Config.WebhookSecret
		}
		delivery := r.webhookBaseURL + "/webhooks/" + l.Name
		if err := tracker.EnsureWebhook(ctx, l.Config.RepoURL, delivery, secret); err != nil {
			slog.ErrorContext(ctx, "webhook install failed", "component", "daemon", "loop", l.Name,
				"repo_url", redact.URLCredentials(l.Config.RepoURL), "delivery", redact.URLCredentials(delivery), "err", err)
			r.mu.Lock()
			lm.webhookOK = false
			lm.webhookReason = "auto-install failed: " + err.Error()
			r.mu.Unlock()
			return
		}
		slog.InfoContext(ctx, "webhook installed", "component", "daemon", "loop", l.Name,
			"repo_url", redact.URLCredentials(l.Config.RepoURL), "delivery", redact.URLCredentials(delivery))
		r.mu.Lock()
		lm.webhookOK = true
		lm.webhookReason = ""
		r.mu.Unlock()
	})
}

// webhookStatusFor reports whether the loop's forge webhook is wired and, when
// it is not, a short human-readable reason. Returns ok=false reason="" for an
// unknown loop name (no mirror built yet) so the runner can still annotate
// from the very first tick.
func (r *mirrorRegistry) webhookStatusFor(name string) (ok bool, reason string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	lm, found := r.loops[name]
	if !found {
		return false, ""
	}
	return lm.webhookOK, lm.webhookReason
}

// build opens the mirror for a loop and starts its Reconciler. It must be
// called with r.mu held.
func (r *mirrorRegistry) build(l *config.Repo, under tracker.Tracker) *loopMirror {
	mm := forgeMetrics{reg: r.reg, loop: l.Name}
	dir := filepath.Join(r.dataDir, l.Name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		slog.WarnContext(r.ctx, "mkdir failed; falling back to passthrough", "component", "forgemirror", "loop", l.Name, "dir", dir, "err", err)
		return &loopMirror{tr: under, metrics: mm}
	}
	path := filepath.Join(dir, "forge.db")
	m, err := forgemirror.Open(path)
	if err != nil {
		slog.WarnContext(r.ctx, "mirror DB unreadable; falling back to passthrough. Delete the DB file to force a fresh ColdSync.",
			"component", "forgemirror", "loop", l.Name, "path", path, "err", err)
		return &loopMirror{tr: under, metrics: mm}
	}
	m.AttachMetrics(mm)
	cached := tracker.NewCachedClient(under, m, tracker.WithCacheObserver(r.reg))
	rec := forgemirror.NewReconciler(m, cached, r.recCfg)
	go rec.Run(r.ctx)

	il, pl := coldSyncLabels(l)
	return &loopMirror{
		mirror:      m,
		tr:          cached,
		metrics:     mm,
		cached:      cached,
		issueLabels: il,
		prLabels:    pl,
	}
}

// mirrorFor returns the open mirror for a loop name, or nil when the loop has
// no mirror yet (not reconciled this process) or is in passthrough mode. Used
// by the webhook handler to MarkDirty.
func (r *mirrorRegistry) mirrorFor(name string) *forgemirror.Mirror {
	r.mu.Lock()
	defer r.mu.Unlock()
	if lm, ok := r.loops[name]; ok {
		return lm.mirror
	}
	return nil
}

// authenticatedLoginFor returns the loop's cached authenticated identity, or
// "" when the loop has no mirror yet or the async fetch has not resolved. Used
// by MarkDirtyFromWebhook to decide whether a delivery is self-authored
// (issue #630). Empty is the safe direction — the caller falls through to the
// normal reconcile rather than silently skipping a real change.
func (r *mirrorRegistry) authenticatedLoginFor(name string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if lm, ok := r.loops[name]; ok {
		return lm.authLogin
	}
	return ""
}

// resolveAuthLoginOnce kicks off the one-off "who am I?" fetch for the loop's
// PAT in a background goroutine. The webhook path reads the cached value
// under r.mu; while it is empty (first webhook lands before the /user call
// completes, or the fetch failed) MarkDirtyFromWebhook falls through to the
// normal reconcile. The goroutine is bounded by r.ctx (daemon lifetime).
func (r *mirrorRegistry) resolveAuthLoginOnce(lm *loopMirror, loopName string) {
	if lm == nil || lm.tr == nil {
		return
	}
	lm.authLoginOnce.Do(func() {
		go func() {
			login, err := lm.tr.AuthenticatedLogin(r.ctx)
			if err != nil {
				slog.WarnContext(r.ctx, "fetch authenticated login for self-suppression failed; falling through to normal reconcile",
					"component", "daemon", "loop", loopName, "err", err)
				return
			}
			login = strings.TrimSpace(login)
			if login == "" {
				return
			}
			r.mu.Lock()
			lm.authLogin = login
			r.mu.Unlock()
			slog.InfoContext(r.ctx, "loop authenticated (drops self-authored issues-webhook reconciles, #630)",
				"component", "daemon", "loop", loopName, "login", login)
		}()
	})
}

// MarkDirtyFromWebhook turns a verified webhook envelope into mirror
// cache-invalidation hints for loopName: it resolves the affected resource
// key(s) and marks them dirty so the loop's Reconciler re-fetches. No-op when
// the loop has no open mirror yet (first tick pending, or passthrough mode).
//
// Self-authored `issues` deliveries — where sender.login matches the loop's
// authenticated identity resolved from its own PAT (Tracker.AuthenticatedLogin) —
// are dropped instead: the write-through path already applied the mutation to
// the mirror in place, so a reconcile-refetch would only burn a REST call to
// re-learn a change the loop itself just made (issue #630). Every other event
// still marks its key(s) dirty, and the hourly resync corrects any divergence
// within its window if the suppression ever mistakes an external change for a
// self-authored one.
//
// The one self-authored exception is a fresh `opened` delivery (issue #663):
// write-through only pre-applies mutations to rows the mirror already holds, but
// a brand-new issue has no row yet, so suppressing its reconcile leaves it
// invisible to the mirror-backed sweep (Tracker.ListIssues) until the hourly
// resync — and the user sees no "received & queued" ack chip for up to an hour.
// So an `issues`/`opened` (GitLab "issue"/"open") event is never suppressed,
// even when the bot authored it. `reopened` stays suppressed: that issue already
// has a mirror row from its original open, and its state flip went through
// write-through.
func (r *mirrorRegistry) MarkDirtyFromWebhook(loopName string, ev webhook.Event, body []byte) {
	m := r.mirrorFor(loopName)
	if m == nil {
		return
	}
	keys := webhook.ResourceKeys(ev, body, m.ResolvePR)
	if ev.Name == "issues" && len(keys) > 0 {
		// #663: never suppress a fresh "opened" delivery — the mirror has no row
		// for a brand-new issue, so dropping its reconcile would keep it out of
		// the mirror-backed sweep (and its ack chip) until the hourly resync.
		// IssueOpenedNumber already narrows to exactly issues/opened (GitLab
		// issue/open); labeled/edited/closed/reopened still fall through to the
		// #630 self-suppression below.
		if _, isOpened := webhook.IssueOpenedNumber(ev, body); !isOpened {
			if bot := r.authenticatedLoginFor(loopName); bot != "" {
				if sender := webhook.SenderLogin(ev, body); sender != "" && strings.EqualFold(sender, bot) {
					slog.InfoContext(r.ctx, "skipping reconcile refetch of self-authored issues event",
						"component", "daemon", "loop", loopName, "sender", sender, "keys", joinResourceKeys(keys))
					return
				}
			}
		}
	}
	for _, key := range keys {
		if err := m.MarkDirty(key); err != nil {
			slog.ErrorContext(r.ctx, "mark dirty failed", "component", "daemon", "key", key, "loop", loopName, "err", err)
		}
	}
}

// joinResourceKeys renders a slice of resource keys as a comma-separated
// list, so a single log line can name every key a skipped self-authored
// delivery would have marked dirty.
func joinResourceKeys(keys []forgemirror.ResourceKey) string {
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = k.String()
	}
	return strings.Join(parts, ",")
}

// issueLabelsBody returns the mirrored label set, body, title and state
// ("open"/"closed") for an issue, for the Web UI's read path
// (webui.Data.IssueMirror). ok is false when the loop has no open mirror yet
// or the issue is not mirrored, in which case IssueView leaves the fields
// empty. It never issues a forge GET — the mirror is the read source of truth
// (see internal/forgemirror).
func (r *mirrorRegistry) issueLabelsBody(loop string, number int) (labels []string, body, title, state string, ok bool) {
	m := r.mirrorFor(loop)
	if m == nil {
		return nil, "", "", "", false
	}
	row, err := m.GetIssue(number)
	if err != nil {
		return nil, "", "", "", false
	}
	return row.Labels, row.Body, row.Title, row.State, true
}

// prForIssue returns the mirrored PR row for a given PR number, for the Web
// UI's PR-diff read path (webui.Data.PRLookup, issue #679). ok is false when
// the loop has no open mirror yet or the PR is not mirrored. It never issues
// a forge GET — the mirror is the read source of truth.
func (r *mirrorRegistry) prForIssue(loop string, number int) (webui.PRInfo, bool) {
	m := r.mirrorFor(loop)
	if m == nil {
		return webui.PRInfo{}, false
	}
	row, err := m.GetPR(number)
	if err != nil {
		return webui.PRInfo{}, false
	}
	return webui.PRInfo{
		Number:     row.Number,
		BaseBranch: row.BaseBranch,
		HeadBranch: row.HeadBranch,
		HeadSHA:    row.HeadSHA,
		HTMLURL:    row.HTMLURL,
	}, true
}

// resyncInterval is the hourly lost-hint backstop cadence: re-list every open
// mirror's watched labels so a dropped webhook (most importantly, discovery of
// newly-labelled work) self-corrects within an hour rather than waiting for the
// next daemon restart. See ISSUE-329.md "Hourly resync".
const resyncInterval = time.Hour

// resyncJitterWindow spreads per-loop resyncs so a multi-loop daemon does not
// fire every loop's list GETs at the same instant.
const resyncJitterWindow = 90 * time.Second

// RunResyncLoop drives the hourly ResyncLists backstop until ctx is cancelled.
// It is meant to run in its own daemon goroutine.
func (r *mirrorRegistry) RunResyncLoop(ctx context.Context) {
	t := time.NewTicker(resyncInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			r.resyncAll(ctx)
		}
	}
}

// resyncAll re-runs ResyncLists for every open mirror, each on its own
// hash-derived jitter offset so they do not stampede the forge. Errors are
// logged, not returned.
func (r *mirrorRegistry) resyncAll(ctx context.Context) {
	r.mu.Lock()
	type job struct {
		name string
		lm   *loopMirror
	}
	jobs := make([]job, 0, len(r.loops))
	for name, lm := range r.loops {
		if lm.cached != nil {
			jobs = append(jobs, job{name, lm})
		}
	}
	r.mu.Unlock()

	var wg sync.WaitGroup
	for _, j := range jobs {
		wg.Add(1)
		go func(name string, lm *loopMirror) {
			defer wg.Done()
			select {
			case <-ctx.Done():
				return
			case <-time.After(resyncJitter(name)):
			}
			stats, err := lm.mirror.ResyncLists(ctx, lm.cached, lm.issueLabels, lm.prLabels)
			lm.metrics.Resynced("periodic")
			if cerr := lm.mirror.Compact(ctx); cerr != nil {
				slog.ErrorContext(ctx, "compact failed", "component", "forgemirror", "loop", name, "err", cerr)
			}
			if err != nil {
				slog.ErrorContext(ctx, "hourly resync failed", "component", "forgemirror", "loop", name, "err", err)
				return
			}
			slog.InfoContext(ctx, "hourly resync re-listed the mirror", "component", "forgemirror", "loop", name,
				"issues", stats.IssuesSeen, "prs", stats.PRsSeen)
		}(j.name, j.lm)
	}
	wg.Wait()
}

// resyncJitter returns a deterministic per-loop offset in [0, resyncJitterWindow)
// derived from the loop name.
func resyncJitter(name string) time.Duration {
	h := fnv.New32a()
	_, _ = h.Write([]byte(name))
	return time.Duration(h.Sum32()%uint32(resyncJitterWindow.Milliseconds())) * time.Millisecond
}

// Close closes every open mirror DB.
func (r *mirrorRegistry) Close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for name, lm := range r.loops {
		if lm.mirror != nil {
			if err := lm.mirror.Close(); err != nil {
				slog.ErrorContext(r.ctx, "close failed", "component", "forgemirror", "loop", name, "err", err)
			}
		}
	}
}

// coldSyncLabels returns the issue labels and PR labels ColdSync / the hourly
// resync should re-list for a loop: every prompt's input/in-process/output/CI
// labels plus the supervisor and plan-PR labels.
func coldSyncLabels(l *config.Repo) (issueLabels, prLabels []string) {
	for _, p := range l.Prompts {
		issueLabels = append(issueLabels, p.InputLabel, p.InProcessLabel, p.OutputLabel)
		if p.CIGateLabel != "" {
			issueLabels = append(issueLabels, p.CIGateLabel)
		}
	}
	// SupervisorLabel + the plan-PR label, plus CIFailureLabel: checkCIWorkflows
	// lists existing ci-failure issues to avoid creating duplicates, so the
	// mirror must know them (a mirror-empty list would let it re-create issues).
	issueLabels = append(issueLabels, config.SupervisorLabel, config.CIFailureLabel, loop.PlanPRLabel)
	prLabels = []string{loop.PlanPRLabel}
	return issueLabels, prLabels
}
