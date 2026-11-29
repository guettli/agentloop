package main

import (
	"context"
	"encoding/json"
	"errors"
	"hash/fnv"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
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

	// now is the clock webhook-delivery freshness is measured against. Set to
	// time.Now by newMirrorRegistry; tests override it.
	now func() time.Time

	// store is the one shared mirror database for every loop (issue #1452).
	// Opened lazily on first build so a daemon with no loops never creates the
	// file, and nil when opening failed -- in which case every loop falls back
	// to passthrough, exactly as a per-loop open failure used to do for one.
	store     *forgemirror.Store
	storeOnce sync.Once
	storeErr  error

	mu    sync.Mutex
	loops map[string]*loopMirror
	// warnedBatch records the loops whose batch mirror read has already been
	// warned about, so a persistently broken DB logs once per loop instead of
	// on every sweep. Guarded by mu: issueMirrorRows is called from the poller
	// and from HTTP handlers concurrently.
	warnedBatch map[string]bool
	// delivered caches the last verified webhook delivery per loop, mirroring
	// the on-disk record written by noteWebhookDelivery. A zero value means
	// "not loaded yet"; loadDeliveryLocked fills it from disk on first use.
	delivered map[string]time.Time
}

// webhookDeliveryFile is the per-loop record of the last verified webhook
// delivery, written next to the loop's other state under repo-data/<loop>/.
// It survives a daemon restart so a repo whose hook was installed by an
// earlier run is not reported as unwired just because this process could not
// re-run the install (issue #964).
const webhookDeliveryFile = "webhook-delivery.json"

// webhookDeliveryTTL is how long an observed delivery counts as proof that the
// forge hook is wired. Long enough that a quiet repo does not flip back to
// "no webhook" over a weekend, short enough that a hook deleted in the forge
// UI resurfaces the warning within a week.
const webhookDeliveryTTL = 7 * 24 * time.Hour

// webhookDeliveryRecord is the on-disk shape of webhookDeliveryFile.
type webhookDeliveryRecord struct {
	LastDelivery time.Time `json:"lastDelivery"`
}

type loopMirror struct {
	mirror   *forgemirror.Mirror // nil in passthrough (DB unreadable)
	tr       tracker.Tracker     // the Tracker the loop uses (CachedClient or bare client)
	metrics  forgeMetrics        // loop-scoped adapter; emits {loop="<name>"} on every series
	coldOnce sync.Once
	// webhookMu serializes the install for this loop. sync.Once used to give
	// that for free; the key-based replacement below does not, and the install
	// is list-then-create, so two concurrent callers could create two hooks.
	// Not r.mu: that guards the registry and must not be held across a network
	// call.
	webhookMu sync.Mutex
	// webhookAttemptedFor is the event-set key the hook was last ATTEMPTED
	// with, or "" when no attempt has been made this process. Attempted, not
	// installed: a failure records the key too, so a broken install is retried
	// once per process rather than on every tick forever — the shared forge
	// token expiring is a recurring event here, and hammering it with three
	// HTTP calls and an ERROR line per loop per tick is the spam #969 removed
	// elsewhere. The auto-install outcome is surfaced to the operator through
	// webhookOK/webhookReason instead.
	//
	// Keying on the event set rather than a plain bool is what makes flipping
	// RepoTriggeredJobs take effect (issue #1224): the desired key changes, so
	// the next tick re-attempts. Guarded by webhookMu.
	webhookAttemptedFor string
	// issueLabels/prLabels drive ColdSync and the hourly resync.
	issueLabels []string
	prLabels    []string
	cached      *tracker.CachedClient // nil in passthrough

	// webhookOK is true once ensureWebhookInstalled has confirmed delivery is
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
		now:            time.Now,
		loops:          map[string]*loopMirror{},
		delivered:      map[string]time.Time{},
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

	// Install the forge webhook here rather than at daemon start: this runs on
	// the first tick that actually finds the loop config, so it runs after the
	// config DB has been read. EnsureWebhook is idempotent.
	r.ensureWebhookInstalled(ctx, lm, l)

	return lm.tr, nil
}

// ensureWebhookInstalled registers the loop's forge webhook, at most once per
// process per event set. Non-fatal: the periodic tick + hourly resync keep the
// loop working without a webhook. The install outcome is recorded on lm so the
// loop runner can warn on issues discovered by periodic polling alone (#540).
//
// Named for what it converges on rather than how often it runs: it used to be
// a sync.Once, but the desired event set depends on RepoTriggeredJobs (issue
// #1224), so a loop that gains or loses the feature must have its hook updated.
// Unchanged config is still attempted exactly once per process, success or
// failure — see webhookAttemptedFor.
func (r *mirrorRegistry) ensureWebhookInstalled(ctx context.Context, lm *loopMirror, l *config.Repo) {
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
	// The desired event set is a function of the loop config, so key the
	// install on it: unchanged config installs once per process (what the old
	// sync.Once gave us), and toggling RepoTriggeredJobs re-installs on the
	// next tick. EnsureWebhook updates an existing hook in place, so the extra
	// call is idempotent.
	want := webhookEventSetKey(l.Config.RepoTriggeredJobs)
	lm.webhookMu.Lock()
	defer lm.webhookMu.Unlock()
	if lm.webhookAttemptedFor == want {
		return
	}
	// Recorded before the attempt, so a failure does not re-enter every tick.
	lm.webhookAttemptedFor = want

	secret := r.webhookSecret
	if l.Config.WebhookSecret != "" {
		secret = l.Config.WebhookSecret
	}
	delivery := r.webhookBaseURL + "/webhooks/" + l.Name
	if err := tracker.EnsureWebhook(ctx, l.Config.RepoURL, delivery, secret, l.Config.RepoTriggeredJobs); err != nil {
		slog.ErrorContext(ctx, "webhook install failed", "component", "daemon", "loop", l.Name,
			"repo_url", redact.URLCredentials(l.Config.RepoURL), "delivery", redact.URLCredentials(delivery), "err", err)
		r.mu.Lock()
		lm.webhookOK = false
		lm.webhookReason = "auto-install failed: " + err.Error()
		r.mu.Unlock()
		return
	}
	slog.InfoContext(ctx, "webhook installed", "component", "daemon", "loop", l.Name,
		"repo_url", redact.URLCredentials(l.Config.RepoURL), "delivery", redact.URLCredentials(delivery),
		"events", want)
	r.mu.Lock()
	lm.webhookOK = true
	lm.webhookReason = ""
	r.mu.Unlock()
}

// webhookEventSetKey names the event set a loop's hook should carry. It exists
// so ensureWebhookInstalled can tell "already installed with the right events"
// from "installed, but the loop has since enabled repo-triggered jobs".
func webhookEventSetKey(repoTriggeredJobs bool) string {
	if repoTriggeredJobs {
		return "base+push"
	}
	return "base"
}

// noteWebhookDelivery records that a signature-verified webhook for the loop
// arrived. It is wired to webui's OnWebhookVerified, so it fires for every
// delivery that passes HMAC verification — including a `ping` and events the
// loop does not act on, both of which prove the hook is wired just as well.
//
// The timestamp is persisted under repo-data/<loop>/ so the proof survives a
// restart: the auto-install may keep failing (expired admin token, missing
// admin:repo_hook) on a repo whose hook an earlier run installed and which is
// delivering fine. A write failure is logged and dropped — the in-memory copy
// still carries this process.
func (r *mirrorRegistry) noteWebhookDelivery(name string) {
	now := r.now()
	r.mu.Lock()
	prev := r.delivered[name]
	r.delivered[name] = now
	r.mu.Unlock()
	// One write per delivery would be pure churn on a busy repo: the record is
	// only read at a 7-day granularity, so refresh it at most hourly.
	if now.Sub(prev) < time.Hour {
		return
	}
	if err := r.writeDelivery(name, now); err != nil {
		slog.WarnContext(r.ctx, "recording webhook delivery failed", "component", "daemon", "loop", name, "err", err)
	}
}

// webhookStatusFor reports whether the loop's forge webhook is wired and, when
// it is not, a short human-readable reason. Returns ok=false reason="" for an
// unknown loop name (no mirror built yet) so the runner can still annotate
// from the very first tick.
//
// A recently observed delivery wins over the install outcome: an arriving,
// correctly-signed webhook is direct evidence that the hook exists and points
// here, whereas the install attempt is only a proxy for it (issue #964).
func (r *mirrorRegistry) webhookStatusFor(name string) (ok bool, reason string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.deliveredRecentlyLocked(name) {
		return true, ""
	}
	lm, found := r.loops[name]
	if !found {
		return false, ""
	}
	return lm.webhookOK, lm.webhookReason
}

// deliveredRecentlyLocked reports whether a verified delivery for the loop
// arrived within webhookDeliveryTTL, loading the persisted record on first
// use. Must be called with r.mu held.
func (r *mirrorRegistry) deliveredRecentlyLocked(name string) bool {
	last, loaded := r.delivered[name]
	if !loaded {
		last = r.readDelivery(name)
		r.delivered[name] = last
	}
	if last.IsZero() {
		return false
	}
	return r.now().Sub(last) < webhookDeliveryTTL
}

// readDelivery returns the persisted last-delivery timestamp for the loop, or
// the zero time when there is no readable record. A missing file is the normal
// case (no delivery seen yet); a malformed one is logged and treated the same.
func (r *mirrorRegistry) readDelivery(name string) time.Time {
	path := filepath.Join(r.dataDir, name, webhookDeliveryFile)
	buf, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return time.Time{}
	}
	if err != nil {
		slog.WarnContext(r.ctx, "reading webhook delivery record failed", "component", "daemon", "loop", name, "path", path, "err", err)
		return time.Time{}
	}
	var rec webhookDeliveryRecord
	if err := json.Unmarshal(buf, &rec); err != nil {
		slog.WarnContext(r.ctx, "webhook delivery record is malformed", "component", "daemon", "loop", name, "path", path, "err", err)
		return time.Time{}
	}
	return rec.LastDelivery
}

// writeDelivery persists the last-delivery timestamp for the loop.
func (r *mirrorRegistry) writeDelivery(name string, at time.Time) error {
	dir := filepath.Join(r.dataDir, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	buf, err := json.Marshal(webhookDeliveryRecord{LastDelivery: at.UTC()})
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, webhookDeliveryFile), buf, 0o644)
}

// storePath is the shared mirror file: one for the whole daemon, with no loop
// component in the path. That is the change -- see issue #1452 and
// internal/forgemirror/schema_v6.sql.
func (r *mirrorRegistry) storePath() string {
	return filepath.Join(r.dataDir, "forge.db")
}

// sharedStore opens the shared database once and runs the one-time import of
// the old per-loop files. Both are idempotent, and both are deliberately done
// here rather than at daemon start: a daemon with no configured loops should
// not create the file at all.
func (r *mirrorRegistry) sharedStore() (*forgemirror.Store, error) {
	r.storeOnce.Do(func() {
		st, err := forgemirror.OpenStore(r.storePath())
		if err != nil {
			r.storeErr = err
			return
		}
		r.store = st
		// Deliberately NO ctx-done closer here. An earlier version spawned one
		// "so WAL is checkpointed on shutdown", but `defer mirrors.Close()` in
		// the daemon already does that at the right point in the unwind. The
		// goroutine only added a race: it closed the database the instant ctx
		// was cancelled, concurrently with the webui's graceful drain, the
		// in-flight-run drain and eleven reconcilers mid-transaction, handing
		// them "sql: database is closed" where they used to get their data.
		// Import before any loop reads: the legacy files are left in place, so
		// this is replayable and a rollback needs no data move. A failure here
		// is logged, not fatal -- the affected loops just start cold.
		if err := forgemirror.ImportPerLoopFiles(st, r.dataDir, r.legacyLoopDirs()); err != nil {
			slog.WarnContext(r.ctx, "per-loop mirror import failed; affected loops start cold and refill from the forge",
				"component", "forgemirror", "err", err)
		}
	})
	if r.storeErr != nil {
		return nil, r.storeErr
	}
	return r.store, nil
}

// legacyLoopDirs lists the directories under dataDir that could hold an old
// per-loop forge.db. Read from disk rather than from config so a loop that has
// since been removed from the config still gets its history imported.
func (r *mirrorRegistry) legacyLoopDirs() []string {
	entries, err := os.ReadDir(r.dataDir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() {
			out = append(out, e.Name())
		}
	}
	return out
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
	store, err := r.sharedStore()
	if err != nil {
		slog.WarnContext(r.ctx, "shared mirror DB unreadable; falling back to passthrough. Delete the DB file to force a fresh ColdSync.",
			"component", "forgemirror", "loop", l.Name, "path", r.storePath(), "err", err)
		return &loopMirror{tr: under, metrics: mm}
	}
	m := store.Loop(l.Name)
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

// MarkDirtyFromWebhook turns a verified webhook envelope into mirror
// cache-invalidation hints for loopName: it resolves the affected resource
// key(s) and marks them dirty so the loop's Reconciler re-fetches. No-op when
// the loop has no open mirror yet (first tick pending, or passthrough mode).
//
// For `issues` events, self-echo is filtered by state, not by sender identity
// (issue #810). The payload carries the issue's post-change labels/state/
// title/body/updated_at, and the mirror row (as updated by any prior
// write-through) carries the same fields. If the two agree the delivery tells
// the loop nothing new — dropping is the #630 saving. If they differ, the
// change is real, no matter who sent it, and the key is marked dirty so the
// next tick sees the new state. This lets an operator running `gh issue edit`
// with the bot's own PAT reach the mirror promptly, which the old
// sender==bot check silently dropped on the floor.
//
// A payload whose updated_at is strictly older than the mirror row's is
// treated as a duplicate/out-of-order delivery and dropped: the row already
// reflects a newer truth, so a refetch would just re-learn what we know.
//
// A payload that doesn't parse into an IssueSnapshot (rare — GitLab-style
// notes, or a shape surprise) falls through to a plain MarkDirty, exactly
// like today. The hourly resync is still the backstop for anything the
// comparison mishandles.
func (r *mirrorRegistry) MarkDirtyFromWebhook(loopName string, ev webhook.Event, body []byte) {
	m := r.mirrorFor(loopName)
	if m == nil {
		return
	}
	keys := webhook.ResourceKeys(ev, body, m.ResolvePR)
	if r.suppressAsSelfEcho(loopName, m, ev, body, keys) {
		return
	}
	for _, key := range keys {
		if err := m.MarkDirty(key); err != nil {
			slog.ErrorContext(r.ctx, "mark dirty failed", "component", "daemon", "key", key, "loop", loopName, "err", err)
		}
	}
}

// suppressAsSelfEcho decides whether an `issues` delivery is a self-echo of a
// mutation the mirror already reflects and should be dropped without marking
// dirty. Returns false — "apply as normal" — for every non-issues event, every
// payload without an extractable snapshot, and every case where the mirror
// row differs from the payload or is missing entirely. Returns true only when
// the two snapshots agree, or when the delivery is a strictly-older duplicate
// of a state we already have.
func (r *mirrorRegistry) suppressAsSelfEcho(loopName string, m *forgemirror.Mirror, ev webhook.Event, body []byte, keys []forgemirror.ResourceKey) bool {
	if ev.Name != "issues" && ev.Name != "issue" {
		return false
	}
	snap, ok := webhook.IssueSnapshotFromWebhook(ev, body)
	if !ok {
		return false
	}
	row, err := m.GetIssue(snap.Number)
	if errors.Is(err, forgemirror.ErrNotFound) {
		// No mirror row yet: the "opened" / never-seen case (#663). MarkDirty
		// so the reconciler pulls the fresh issue into the mirror — dropping
		// here would keep it invisible to the sweep until the hourly resync.
		return false
	}
	if err != nil {
		slog.ErrorContext(r.ctx, "get issue for self-echo check failed", "component", "daemon",
			"loop", loopName, "issue", snap.Number, "err", err)
		return false
	}
	if issueMatchesSnapshot(row, snap) {
		slog.InfoContext(r.ctx, "skipping reconcile refetch of issues event that matches mirror row",
			"component", "daemon", "loop", loopName, "issue", snap.Number, "keys", joinResourceKeys(keys))
		return true
	}
	if !snap.UpdatedAt.IsZero() && !row.UpdatedAt.IsZero() && row.UpdatedAt.After(snap.UpdatedAt) {
		slog.InfoContext(r.ctx, "skipping stale issues event older than mirror row",
			"component", "daemon", "loop", loopName, "issue", snap.Number,
			"payload_updated_at", snap.UpdatedAt, "row_updated_at", row.UpdatedAt)
		return true
	}
	return false
}

// issueMatchesSnapshot reports whether the mirror row already reflects the
// state the webhook payload carries. Labels are compared as sets — GitHub
// stably orders them but the mirror stores them in payload order too, so
// this is defence in depth against any provider that shuffles them.
func issueMatchesSnapshot(row forgemirror.IssueRow, snap webhook.IssueSnapshot) bool {
	if row.State != snap.State {
		return false
	}
	if row.Title != snap.Title {
		return false
	}
	if row.Body != snap.Body {
		return false
	}
	return equalLabelSets(row.Labels, snap.Labels)
}

func equalLabelSets(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	as := append([]string(nil), a...)
	bs := append([]string(nil), b...)
	slices.Sort(as)
	slices.Sort(bs)
	return slices.Equal(as, bs)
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

// issueMirrorRows returns the mirrored rows for the named issues of a loop in
// one query, keyed by number, for webui.Data.IssueMirrorAll. The read path
// prefetches with this rather than calling issueMirrorRow once per issue
// (issue #1452): a sweep of 1,671 issues was 1,671 point queries, four times
// per five-second tick.
//
// Never carries bodies -- same reasoning as the body-free point read.
func (r *mirrorRegistry) issueMirrorRows(loop string, numbers []int) map[int]webui.IssueMirrorRow {
	m := r.mirrorFor(loop)
	if m == nil {
		return nil
	}
	sums, err := m.ListIssueSummaries(numbers)
	if err != nil {
		// Returning nil makes the caller fall back to per-issue lookups, which
		// is the pre-batch behaviour: slower, but not wrong.
		//
		// Logged once per loop rather than every sweep. This runs four times
		// per loop per tick plus once per HTTP request, so an unthrottled warn
		// on a persistently broken DB is ~9 lines a second forever, drowning
		// the log that would explain it.
		if r.markBatchWarned(loop) {
			slog.WarnContext(r.ctx, "batch mirror read failed; falling back to per-issue lookups",
				"component", "forgemirror", "loop", loop, "err", err)
		}
		return nil
	}
	r.clearBatchWarned(loop)
	out := make(map[int]webui.IssueMirrorRow, len(sums))
	for n, s := range sums {
		out[n] = webui.IssueMirrorRow{
			Labels:      s.Labels,
			Title:       s.Title,
			State:       s.State,
			BodyPreview: s.BodyPreview,
			FetchedAt:   s.FetchedAt,
			OK:          true,
		}
	}
	return out
}

// markBatchWarned reports whether this is the first batch-read failure for the
// loop, recording it either way.
func (r *mirrorRegistry) markBatchWarned(loop string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.warnedBatch == nil {
		r.warnedBatch = map[string]bool{}
	}
	if r.warnedBatch[loop] {
		return false
	}
	r.warnedBatch[loop] = true
	return true
}

// clearBatchWarned re-arms the warning after a successful read, so a problem
// that recurs after recovering is reported again.
func (r *mirrorRegistry) clearBatchWarned(loop string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.warnedBatch, loop)
}

// issueMirrorRow returns the mirrored label set, title, state
// ("open"/"closed") and one-line body preview for an issue, for the Web UI's
// read path (webui.Data.IssueMirror). OK is false when the loop has no open
// mirror yet or the issue is not mirrored, in which case IssueView leaves the
// fields empty. It never issues a forge GET — the mirror is the read source of
// truth (see internal/forgemirror).
//
// withBody selects which read runs. Without it this uses GetIssueSummary,
// which does not SELECT the body at all: the event poller calls this once per
// issue per 5s sweep, and fetching every body there made the mirror's
// columnText the daemon's largest single allocator (issue #1452). The callers
// that actually render the markdown — the issue detail page and the plan-diff
// view — pass true and get the full row.
func (r *mirrorRegistry) issueMirrorRow(loop string, number int, withBody bool) webui.IssueMirrorRow {
	m := r.mirrorFor(loop)
	if m == nil {
		return webui.IssueMirrorRow{}
	}
	if !withBody {
		sum, err := m.GetIssueSummary(number)
		if err != nil {
			return webui.IssueMirrorRow{}
		}
		return webui.IssueMirrorRow{
			Labels:      sum.Labels,
			Title:       sum.Title,
			State:       sum.State,
			BodyPreview: sum.BodyPreview,
			FetchedAt:   sum.FetchedAt,
			OK:          true,
		}
	}
	row, err := m.GetIssue(number)
	if err != nil {
		return webui.IssueMirrorRow{}
	}
	return webui.IssueMirrorRow{
		Labels:      row.Labels,
		Title:       row.Title,
		State:       row.State,
		BodyPreview: row.BodyPreview,
		Body:        row.Body,
		FetchedAt:   rfc3339OrEmpty(row.FetchedAt),
		OK:          true,
	}
}

// issueComments returns the mirrored comment thread (oldest first) for an
// issue, for the Web UI's escalation-reason read path
// (webui.Data.IssueComments, issue #1317). ok is false when the loop has no
// open mirror yet or the issue is not mirrored. It never issues a forge GET —
// the mirror is the read source of truth (see internal/forgemirror).
func (r *mirrorRegistry) issueComments(loop string, number int) ([]webui.CommentView, bool) {
	m := r.mirrorFor(loop)
	if m == nil {
		return nil, false
	}
	rows, err := m.ListIssueComments(number)
	if err != nil {
		return nil, false
	}
	out := make([]webui.CommentView, 0, len(rows))
	for _, row := range rows {
		out = append(out, webui.CommentView{
			Author:    row.Author,
			Body:      row.Body,
			CreatedAt: row.CreatedAt,
		})
	}
	return out, true
}

// applyIssueLabels write-throughs a just-issued label change into the loop's
// forgemirror, mirroring what tracker.CachedClient.SetLabels does for the
// loop's own writes. It is wired as webui.Config.MirrorApplyLabels so a Web UI
// action (which uses a per-user PAT tracker.Client, not the CachedClient)
// still updates the mirror synchronously — the SPA's post-action reload then
// observes the new labels instead of the pre-change snapshot (issue #897).
// The row is also marked dirty so the Reconciler re-fetches shortly, matching
// CachedClient and catching any drift with the forge. No-op when the loop has
// no open mirror yet or the issue is not mirrored; the hourly resync remains
// the backstop.
func (r *mirrorRegistry) applyIssueLabels(loop string, number int, labels []string) {
	m := r.mirrorFor(loop)
	if m == nil {
		return
	}
	if err := m.SetIssueLabels(number, labels); err != nil {
		slog.ErrorContext(r.ctx, "mirror apply labels failed", "component", "daemon", "loop", loop, "issue", number, "err", err)
	}
	if err := m.MarkDirty(forgemirror.IssueKey(number)); err != nil {
		slog.ErrorContext(r.ctx, "mirror mark dirty after apply labels failed", "component", "daemon", "loop", loop, "issue", number, "err", err)
	}
}

// applyIssueState is applyIssueLabels' sibling for issue-state changes
// (open/closed). Wired as webui.Config.MirrorApplyIssueState so a Web UI
// Reopen (issue #960) updates the mirror synchronously — the SPA's
// post-action reload then observes the new state and drops the Reopen-only
// Actions panel back to the full set.
func (r *mirrorRegistry) applyIssueState(loop string, number int, state string) {
	m := r.mirrorFor(loop)
	if m == nil {
		return
	}
	if err := m.SetIssueState(number, state); err != nil {
		slog.ErrorContext(r.ctx, "mirror apply issue state failed", "component", "daemon", "loop", loop, "issue", number, "err", err)
	}
	if err := m.MarkDirty(forgemirror.IssueKey(number)); err != nil {
		slog.ErrorContext(r.ctx, "mirror mark dirty after apply issue state failed", "component", "daemon", "loop", loop, "issue", number, "err", err)
	}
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
		Author:     row.Author,
	}, true
}

// prState returns the mirrored PR's current lifecycle state ("open" /
// "closed" / "merged") for the given PR number, for the Web UI's issue-list
// PR-column read path (webui.Data.PRState, issue #926). ok is false when the
// loop has no open mirror yet or the PR is not mirrored. It never issues a
// forge GET — the mirror is the read source of truth.
func (r *mirrorRegistry) prState(loop string, prNumber int) (string, bool) {
	m := r.mirrorFor(loop)
	if m == nil {
		return "", false
	}
	row, err := m.GetPR(prNumber)
	if err != nil {
		return "", false
	}
	return row.State, true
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

// Close releases the shared mirror database. Called from the daemon's defer
// on shutdown, which is the right point in the unwind: closing earlier would
// cut off readers that are still draining.
func (r *mirrorRegistry) Close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	// ONE database now, so one Close -- not one per loop. Closing per handle
	// would close the shared file on the first iteration and leave the other
	// ten loops reading a closed database (issue #1452).
	if r.store == nil {
		return
	}
	if err := r.store.Close(); err != nil {
		slog.ErrorContext(r.ctx, "closing the shared mirror database failed", "component", "forgemirror", "err", err)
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

// rfc3339OrEmpty renders a mirror timestamp the same way the summary read
// returns it (the summary reads the stored string straight out of the column),
// so both paths feed the SSE change digest an identical value.
func rfc3339OrEmpty(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}
