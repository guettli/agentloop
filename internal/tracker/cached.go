package tracker

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	forges "github.com/git-pkgs/forge"

	"github.com/guettli/agentloop/internal/forgeapi"
	"github.com/guettli/agentloop/internal/forgemirror"
)

// CachedClient is a Tracker that serves reads from a forgemirror.Mirror and
// forwards writes to an underlying Tracker (the live forge client), applying
// the known mutation to the mirror in place so a read-after-write observes it.
//
// It also implements forgemirror.Fetcher and forgemirror.ListFetcher: those
// methods perform the *underlying* forge GETs the Reconciler and ColdSync use
// to (re)populate the mirror. So the daemon constructs one CachedClient per loop
// and uses it as the loop's Tracker, the Reconciler's Fetcher, and ColdSync's
// ListFetcher.
//
// Read policy and its deviations from a strict "reads never GET" model are
// documented in questions.md #8: lists are pure-mirror; point reads
// (GetIssue/GetPR/comments/FindPR) are mirror-first with populate-on-miss to
// avoid a false ErrNotFound; GetCIStatus/ListWorkflowRuns pass through with a
// short cache, and ListIssueLabelEvents is mirror-served behind an updated_at
// freshness gate (issue #628).
type CachedClient struct {
	under  Tracker
	mirror *forgemirror.Mirror

	// labelEnsured records the time each (name, description) pair was last
	// successfully forwarded to the underlying client, so a busy daemon does not
	// re-issue the per-label GET on every tick (issue #422). The TTL is
	// labelEnsureBackstop; on expiry the next call forwards and re-stamps.
	labelMu      sync.Mutex
	labelEnsured map[string]time.Time

	// accessChecked memoises the write-access preflight (issue #468). A
	// successful check is served from cache for accessCheckBackstop; the
	// last-seen ErrNoWriteAccess is replayed for the same window so the
	// failure is logged once per backstop window instead of every tick.
	accessMu      sync.Mutex
	accessAt      time.Time
	accessErr     error
	accessHasSeen bool

	// workflowRunsAt and workflowRuns memoise the most recent ListWorkflowRuns
	// result. checkCIWorkflows polls them once per tick — on a busy daemon a
	// webhook-driven cascade of ticks would otherwise re-issue a 100-run
	// listing each time (issue #487). The TTL is workflowRunsTTL.
	workflowRunsMu      sync.Mutex
	workflowRunsAt      time.Time
	workflowRuns        []WorkflowRun
	workflowRunsHasSeen bool

	// openPRsAt and openPRs memoise the most recent ListOpenPRs result.
	// reconcileCodePRs and pollPRFeedback both call it once per tick, so a
	// webhook-driven cascade of ticks would otherwise re-issue an open-PR
	// listing each time and add to the same 5000/hr pressure as the
	// label-ensure storm (issue #422 covered ensureLabels, not this call).
	// The TTL is openPRsTTL; a PR write through this client (ClosePR /
	// CreatePR) drops the cache so a loop-driven mutation is reflected
	// immediately rather than after the TTL.
	openPRsMu      sync.Mutex
	openPRsAt      time.Time
	openPRs        []PR
	openPRsHasSeen bool

	// now is the clock used by the label-ensure cache; tests override it to
	// drive the backstop without sleeping. Defaults to time.Now.
	now func() time.Time

	// observer receives cache hit/miss events so the /metrics endpoint can
	// expose a per-cache hit ratio (issue #512). nil disables recording so
	// existing tests do not need an observer to construct a CachedClient.
	observer forgeapi.Observer
}

// CachedOption configures a CachedClient. Options are additive; see
// WithCacheObserver.
type CachedOption func(*CachedClient)

// WithCacheObserver routes cache hit/miss counts through obs. Production code
// passes the shared metrics.Registry so the same series shows up under
// `agentloop_forge_api_cache_total{cache,result}`.
func WithCacheObserver(obs forgeapi.Observer) CachedOption {
	return func(c *CachedClient) { c.observer = obs }
}

// labelEnsureBackstop bounds how long a successfully-ensured label is served
// from the in-memory cache before the underlying client is consulted again.
// Labels are effectively constant at runtime, but a label deleted out of band
// must be recreated within this window rather than only on daemon restart.
const labelEnsureBackstop = time.Hour

// accessCheckBackstop bounds how long a write-access verdict is cached before
// the underlying client is re-consulted. Permissions change rarely; a long
// window keeps the per-tick forge load bounded, and on failure replays the
// same actionable line once per window instead of per tick (issue #468).
// On a GitHub-backed Client the revalidation past the backstop also issues an
// If-None-Match conditional request (issue #555), so the typical expiry costs
// zero quota — the long window is set to once per shift rather than per
// tick to balance "freshly-granted permission is observed promptly" against
// "we never burn the budget on an immutable state".
const accessCheckBackstop = 6 * time.Hour

// workflowRunsTTL bounds how long a ListWorkflowRuns result is served from the
// in-memory cache before re-fetching live. The poll runs once per tick from
// checkCIWorkflows; on a busy webhook-driven daemon the same 100-run listing
// would otherwise be issued many times per minute. A short window keeps the
// gate responsive when a workflow finishes mid-tick while still cutting the
// per-hour call count for the steady state by an order of magnitude.
const workflowRunsTTL = time.Minute

// openPRsTTL bounds how long a ListOpenPRs result is served from the in-memory
// cache before re-fetching live. It is short for the same reason as
// workflowRunsTTL: the consumers (the code-PR reaper and the PR-feedback poll)
// run once per tick, and a brief staleness only delays acting on a
// just-opened/closed PR by at most one window — acceptable for both. Loop-driven
// PR writes invalidate the cache, so the staleness applies only to out-of-band
// changes (a human or an agent's own `gh pr` call).
const openPRsTTL = time.Minute

// NewCachedClient wraps under with mirror. Pass WithCacheObserver to feed
// cache hit/miss into the metrics registry.
func NewCachedClient(under Tracker, mirror *forgemirror.Mirror, opts ...CachedOption) *CachedClient {
	c := &CachedClient{
		under:        under,
		mirror:       mirror,
		labelEnsured: map[string]time.Time{},
		now:          time.Now,
	}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

// recordCache reports a cache lookup to the configured observer. Names are
// intentionally short and stable — they become a Prometheus label value, so
// the cardinality is bounded by the number of distinct caches.
func (c *CachedClient) recordCache(name string, hit bool) {
	if c.observer == nil {
		return
	}
	result := "miss"
	if hit {
		result = "hit"
	}
	c.observer.RecordCache(name, result)
}

var (
	_ Tracker                 = (*CachedClient)(nil)
	_ forgemirror.Fetcher     = (*CachedClient)(nil)
	_ forgemirror.ListFetcher = (*CachedClient)(nil)
)

// ---- reads ----------------------------------------------------------------

// ListIssuesByLabel serves purely from the mirror (ColdSync + the hourly resync
// own these lists). On a mirror error it falls back to the live client.
func (c *CachedClient) ListIssuesByLabel(ctx context.Context, label string, openOnly bool) ([]forges.Issue, error) {
	rows, err := c.mirror.ListIssuesByLabel(label, openOnly)
	if err != nil {
		return c.under.ListIssuesByLabel(ctx, label, openOnly)
	}
	out := make([]forges.Issue, 0, len(rows))
	for _, r := range rows {
		out = append(out, forgeIssueFromRow(r))
	}
	return out, nil
}

// ListIssues serves purely from the mirror. The reverse-deps reconcile path
// is mirror-only by design: it walks every mirrored issue once per tick and a
// fallback live "list all issues" call would defeat the rate-budget the mirror
// is there to protect.
func (c *CachedClient) ListIssues(_ context.Context, openOnly bool) ([]forges.Issue, error) {
	rows, err := c.mirror.ListIssues(openOnly)
	if err != nil {
		return nil, err
	}
	out := make([]forges.Issue, 0, len(rows))
	for _, r := range rows {
		out = append(out, forgeIssueFromRow(r))
	}
	return out, nil
}

// GetIssue serves the mirror row; on a miss it populates from one underlying
// GET (avoids a false ErrNotFound for an issue the mirror hasn't learned yet).
func (c *CachedClient) GetIssue(ctx context.Context, number int) (forges.Issue, error) {
	row, err := c.mirror.GetIssue(number)
	if err == nil {
		return forgeIssueFromRow(row), nil
	}
	if !errors.Is(err, forgemirror.ErrNotFound) {
		slog.WarnContext(ctx, "mirror GetIssue failed, falling back to forge", "component", "forgemirror", "issue", number, "err", err)
	}
	issue, ferr := c.under.GetIssue(ctx, number)
	if ferr != nil {
		return forges.Issue{}, ferr
	}
	_, _ = c.mirror.UpsertIssue(issueRowFromForge(issue))
	return issue, nil
}

// GetPR serves the mirror row; on a miss it populates from one underlying GET.
// On a hit whose mergeability is still unknown it marks the PR dirty so the
// Reconciler re-fetches (loop-driven reconcile for the pending transition).
func (c *CachedClient) GetPR(ctx context.Context, number int) (*PRDetail, error) {
	row, err := c.mirror.GetPR(number)
	if err == nil {
		// "" (seeded, never computed) and "unknown" are both pending → nudge a
		// reconcile so the merge gate gets a real verdict instead of erroring.
		if row.Mergeability == "" || row.Mergeability == string(MergeableUnknown) {
			_ = c.mirror.MarkDirty(forgemirror.PRKey(number))
		}
		return prDetailFromRow(row), nil
	}
	if !errors.Is(err, forgemirror.ErrNotFound) {
		slog.WarnContext(ctx, "mirror GetPR failed, falling back to forge", "component", "forgemirror", "pr", number, "err", err)
	}
	d, ferr := c.under.GetPR(ctx, number)
	if ferr != nil {
		return nil, ferr
	}
	_, _ = c.mirror.UpsertPR(prRowFromDetail(d))
	return d, nil
}

// ListIssueComments serves the mirror; an unpopulated set is filled from the
// live client so the snapshot-diff never mistakes "not mirrored yet" for "zero
// comments". A previously-populated empty set is served straight from the
// mirror, with no live GET (issue #349).
func (c *CachedClient) ListIssueComments(ctx context.Context, number int) ([]forges.Comment, error) {
	return c.listComments(ctx, "issue", number, c.under.ListIssueComments)
}

// ListPRComments behaves like ListIssueComments for a PR.
func (c *CachedClient) ListPRComments(ctx context.Context, prNumber int) ([]forges.Comment, error) {
	return c.listComments(ctx, "pr", prNumber, c.under.ListPRComments)
}

func (c *CachedClient) listComments(ctx context.Context, kind string, n int, fetch func(context.Context, int) ([]forges.Comment, error)) ([]forges.Comment, error) {
	// The populated marker (stamped by ReplaceComments) is what lets us tell
	// apart "genuinely zero comments on the forge" from "nothing mirrored yet".
	// With a bare len(rows) > 0 check, comment-less issues fell through to a
	// live GET on every snapshot-diff tick.
	if populated, perr := c.mirror.CommentsPopulated(kind, n); perr == nil && populated {
		var (
			rows []forgemirror.CommentRow
			err  error
		)
		if kind == "pr" {
			rows, err = c.mirror.ListPRComments(n)
		} else {
			rows, err = c.mirror.ListIssueComments(n)
		}
		if err == nil {
			return forgeCommentsFromRows(rows), nil
		}
	}
	// Not populated yet (or mirror error): one live GET to seed the mirror.
	comments, ferr := fetch(ctx, n)
	if ferr != nil {
		return nil, ferr
	}
	_ = c.mirror.ReplaceComments(kind, n, commentRowsFromForge(comments))
	return comments, nil
}

// FindPRByBranchPrefix scans the mirror; on no match it falls through to the
// live client (the agent opens its PR from a worker Pod, so the daemon only
// learns of it via a webhook — the loop must still be able to find it).
//
// accept filters every source the same way (guettli/agentloop#1596): a
// rejected PR is skipped and the scan moves on to the next match, so a
// stranger's PR on an "issue-<N>-" branch neither becomes the issue's PR nor
// hides the real one.
func (c *CachedClient) FindPRByBranchPrefix(ctx context.Context, prefix string, accept PRAcceptFunc) (*PR, error) {
	pr, ok, unknownAuthor := c.findMirroredPR(prefix, accept)
	if ok {
		return pr, nil
	}
	if unknownAuthor {
		// A row from before schema v8 lacks its author. Fill in every
		// matching row's author from the TTL-cached open-PR listing — the
		// stranger's rows too, or they would force a live lookup on every
		// probe forever — then ask the mirror again.
		if prs, lerr := c.ListOpenPRs(ctx); lerr == nil {
			for _, lp := range prs {
				if strings.HasPrefix(lp.Head, prefix) {
					_ = c.mirror.BackfillPRAuthor(lp.Number, lp.Author)
				}
			}
			if pr, ok, _ := c.findMirroredPR(prefix, accept); ok {
				return pr, nil
			}
		}
	}
	// On GitHub the shared open-PR listing is TTL-cached, conditional
	// (304-friendly) and now carries the head SHA, so resolve the branch from it
	// instead of issuing an uncached /pulls list on every probe. The per-tick
	// auto-merge, stacked-PR and dependency scans call this repeatedly; routing
	// them through one cached listing removes what production metrics showed to
	// be the single biggest REST consumer — a full /pulls list per call, almost
	// never conditional (issue #618).
	if _, ok := c.under.(conditionalTracker); ok {
		prs, lerr := c.ListOpenPRs(ctx)
		if lerr != nil {
			return nil, lerr
		}
		matchedWithoutSHA := false
		for _, pr := range prs {
			if !strings.HasPrefix(pr.Head, prefix) || !accept.accepts(pr) {
				continue
			}
			if pr.HeadSHA == "" {
				// A matching PR whose head SHA the listing did not carry (rare on
				// GitHub); resolve it live below rather than return an empty SHA.
				matchedWithoutSHA = true
				continue
			}
			c.mirrorFoundPR(&pr)
			return &PR{Number: pr.Number, Head: pr.Head, HeadSHA: pr.HeadSHA, HTMLURL: pr.HTMLURL, Author: pr.Author}, nil
		}
		if !matchedWithoutSHA {
			// The open-PR list is authoritative for open PRs, so a prefix absent
			// from it means no such open PR — no second /pulls list needed.
			return nil, nil
		}
	}
	pr, ferr := c.under.FindPRByBranchPrefix(ctx, prefix, accept)
	if ferr != nil || pr == nil {
		return pr, ferr
	}
	c.mirrorFoundPR(pr)
	return pr, nil
}

// findMirroredPR serves FindPRByBranchPrefix from the mirror when the mirror
// can answer on its own. It walks the matching rows lowest number first,
// skipping rows accept rejects, and gives up (ok=false, so the caller asks the
// forge) at the first row it cannot judge:
//   - an empty head_sha: rows seeded by ColdSync/FetchPRsByLabel/FetchPR carry
//     none, and the caller feeds HeadSHA into GetCIStatus — an empty SHA
//     produces a malformed forge request ("path segment empty");
//   - an empty author: a row mirrored before schema v8, or by the GraphQL
//     batch. Unknown is not allowed — the live path learns the login and
//     backfills it.
//
// unknownAuthor reports that it gave up on an author-less row, which the
// caller can repair from a listing.
func (c *CachedClient) findMirroredPR(prefix string, accept PRAcceptFunc) (pr *PR, ok, unknownAuthor bool) {
	rows, err := c.mirror.ListOpenPRsByBranchPrefix(prefix)
	if err != nil {
		return nil, false, false
	}
	for _, row := range rows {
		if row.HeadSHA == "" {
			return nil, false, false
		}
		if row.Author == "" {
			return nil, false, true
		}
		pr := PR{Number: row.Number, Head: row.HeadBranch, HeadSHA: row.HeadSHA, HTMLURL: row.HTMLURL, Author: row.Author}
		if accept.accepts(pr) {
			return &pr, true, false
		}
	}
	return nil, false, false
}

// mirrorFoundPR records a PR the live path resolved, head SHA and author
// included, so the next lookup for it is a mirror hit.
func (c *CachedClient) mirrorFoundPR(pr *PR) {
	_, _ = c.mirror.UpsertPR(forgemirror.PRRow{
		Number: pr.Number, State: "open", Mergeability: string(MergeableUnknown),
		HeadBranch: pr.Head, HeadSHA: pr.HeadSHA, HTMLURL: pr.HTMLURL, Author: pr.Author,
	})
}

// FindMergedPRByBranchPrefix forwards straight to the live client. The mirror
// does not index closed/merged PRs, and the caller (pollAutoMerge's safety
// net, issue #893) only exercises this path when the open-PR sweep already
// returned nothing — so this stays out of the hot path.
func (c *CachedClient) FindMergedPRByBranchPrefix(ctx context.Context, prefix string, accept PRAcceptFunc) (*PR, error) {
	return c.under.FindMergedPRByBranchPrefix(ctx, prefix, accept)
}

// ListPRsByLabel serves purely from the mirror, falling back on a mirror error.
func (c *CachedClient) ListPRsByLabel(ctx context.Context, label string) ([]PR, error) {
	rows, err := c.mirror.ListPRsByLabel(label)
	if err != nil {
		return c.under.ListPRsByLabel(ctx, label)
	}
	out := make([]PR, 0, len(rows))
	for _, r := range rows {
		out = append(out, PR{Number: r.Number, Head: r.HeadBranch, HeadSHA: r.HeadSHA, HTMLURL: r.HTMLURL, Author: r.Author, Labels: append([]string(nil), r.Labels...)})
	}
	return out, nil
}

// ListOpenPRs goes to the live client (the mirror's PR list is seeded from
// per-label cold-syncs, so an open PR carrying no loop-tracked label is absent,
// and the code-PR reaper needs every open PR including human-opened ones), but
// serves the most recent result from a short in-memory cache (openPRsTTL) so a
// webhook-driven cascade of ticks does not re-issue the listing every few
// seconds (issue #422's residual rate-limit pressure). A live-client error is
// returned through and not cached. ClosePR / CreatePR invalidate the cache so a
// loop-driven mutation is visible on the next call.
func (c *CachedClient) ListOpenPRs(ctx context.Context) ([]PR, error) {
	c.openPRsMu.Lock()
	if c.openPRsHasSeen && c.now().Sub(c.openPRsAt) < openPRsTTL {
		prs := c.openPRs
		c.openPRsMu.Unlock()
		c.recordCache("list_open_prs", true)
		return prs, nil
	}
	haveCached := c.openPRsHasSeen
	c.openPRsMu.Unlock()
	cond, ok := c.under.(conditionalTracker)
	if !ok {
		c.recordCache("list_open_prs", false)
		prs, err := c.under.ListOpenPRs(ctx)
		if err != nil {
			return nil, err
		}
		c.stashOpenPRs(prs)
		return prs, nil
	}
	// Only revalidate with the stored ETag when we still hold the payload to
	// serve on a 304. After a restart the in-memory slot is empty while the ETag
	// persists in the mirror, so an unguarded conditional GET would take the
	// notModified branch and return the nil slot as an empty PR list (issue
	// #612). Dropping prevEtag makes the first post-restart call a normal GET
	// that repopulates the slot; subsequent ticks revalidate for free.
	prevEtag := ""
	if haveCached {
		prevEtag, _, _, _ = c.mirror.GetETag(forgemirror.OpenPRsKey())
	}
	prs, notModified, etag, err := cond.ListOpenPRsConditional(ctx, prevEtag)
	if err != nil {
		return nil, err
	}
	if notModified {
		c.recordCache("list_open_prs", true)
		c.openPRsMu.Lock()
		cached := c.openPRs
		c.openPRsAt = c.now()
		c.openPRsMu.Unlock()
		_ = c.mirror.TouchFetchedAt(forgemirror.OpenPRsKey(), c.now())
		return cached, nil
	}
	c.recordCache("list_open_prs", false)
	c.stashOpenPRs(prs)
	if etag != "" {
		_ = c.mirror.SetETag(forgemirror.OpenPRsKey(), etag, c.now())
	}
	return prs, nil
}

// stashOpenPRs updates the in-memory ListOpenPRs cache slot under the mutex.
func (c *CachedClient) stashOpenPRs(prs []PR) {
	c.openPRsMu.Lock()
	c.openPRsAt = c.now()
	c.openPRs = prs
	c.openPRsHasSeen = true
	c.openPRsMu.Unlock()
}

// invalidateOpenPRs drops the ListOpenPRs cache so the next call re-fetches
// live. Called from the PR-write paths (ClosePR / CreatePR) so a loop-driven
// open/close is reflected immediately rather than after openPRsTTL — which also
// stops the code-PR reaper from re-closing (and re-commenting on) a PR it
// already closed earlier in the same TTL window.
//
// It also drops the persisted ETag for OpenPRsKey so the next ListOpenPRs sends
// an unconditional GET, not an If-None-Match revalidation that GitHub would
// answer with 304 + the pre-mutation list (issue #555).
func (c *CachedClient) invalidateOpenPRs() {
	c.openPRsMu.Lock()
	c.openPRsHasSeen = false
	c.openPRsMu.Unlock()
	_ = c.mirror.DeleteETag(forgemirror.OpenPRsKey())
}

// ciCacheTTL bounds how long a terminal CI verdict is served from the mirror
// before re-fetching live. It is short because a verdict can still change (a CI
// re-run) and the gate it feeds is decision-critical; pending verdicts are
// never cached.
const ciCacheTTL = 30 * time.Second

// IsCIRunning forwards to the wrapped tracker when it implements
// CIRunningReporter (issue #1574). It is never cached: the CI-pending watchdog
// asks only once its short deadline has passed, and it needs the live answer.
func (c *CachedClient) IsCIRunning(ctx context.Context, branch, sha string) (bool, error) {
	rr, ok := c.under.(CIRunningReporter)
	if !ok {
		return false, nil
	}
	return rr.IsCIRunning(ctx, branch, sha)
}

// GetCIStatus serves a fresh terminal verdict from the mirror; a pending,
// stale, or missing verdict is fetched live and the result cached. Because CI
// is volatile and gates merges, the cache window is short and pending always
// re-fetches — but a busy poll loop on a settled PR is served from the mirror.
func (c *CachedClient) GetCIStatus(ctx context.Context, branch, sha string) (string, error) {
	if sha == "" {
		// No resolved head commit yet — treat as pending rather than issuing a
		// malformed forge request (empty path segment).
		return CIStatusPending, nil
	}
	if status, ok := c.mirror.FreshCIStatus(sha, ciCacheTTL); ok {
		return status, nil
	}
	status, err := c.under.GetCIStatus(ctx, branch, sha)
	if err != nil {
		return "", err
	}
	_ = c.mirror.SetCIStatus(sha, branch, status)
	return status, nil
}

// ListWorkflowRuns serves the most recent result from a short in-memory cache
// (workflowRunsTTL) and forwards to the live client on a miss. checkCIWorkflows
// polls this once per tick; the cache cuts the per-hour API cost from "one
// listing per tick" to "one listing per TTL" on a webhook-driven busy daemon
// (issue #487). A live-client error is returned through and not cached.
//
// On a GitHub-backed underlying client the miss path issues a conditional
// GET (If-None-Match against the stored ETag), so an unchanged listing comes
// back as 304 Not Modified and is served from the in-memory slot without
// costing any rate-limit quota (issue #555).

// BehindUpstream forwards to the live client uncached. Each call costs two
// GitHub REST calls (repo get + commit compare). checkUpstreamSync gates on the
// cheap issue listing first and only reaches BehindUpstream when it might act
// (no open sync issue and past the cooldown), so this is not polled while a
// sync is in flight; caching a two-call, rarely-reached compare would add
// staleness for little gain.
func (c *CachedClient) BehindUpstream(ctx context.Context) (int, bool, string, error) {
	return c.under.BehindUpstream(ctx)
}

// ListIssuesByLabelLive bypasses the mirror and forwards to the live client so
// the returned issues carry CreatedAt/State (the mirror row stores neither).
func (c *CachedClient) ListIssuesByLabelLive(ctx context.Context, label string, openOnly bool) ([]forges.Issue, error) {
	return c.under.ListIssuesByLabelLive(ctx, label, openOnly)
}

// GetIssueLive bypasses the mirror and reads the issue from the forge, then
// upserts the result so the mirror row is repaired by the same call (same shape
// as GetIssue's miss path). The label state machine uses it so a loop/* move is
// never computed from a label set the mirror learned a tick ago (issue #1492).
func (c *CachedClient) GetIssueLive(ctx context.Context, number int) (forges.Issue, error) {
	issue, err := c.under.GetIssue(ctx, number)
	if err != nil {
		return forges.Issue{}, err
	}
	_, _ = c.mirror.UpsertIssue(issueRowFromForge(issue))
	return issue, nil
}

// SyncUpstream forwards to the live client — it mutates the forge (branch, merge,
// PR) so there is nothing to cache.
func (c *CachedClient) SyncUpstream(ctx context.Context, prLabels []string) (SyncUpstreamResult, error) {
	return c.under.SyncUpstream(ctx, prLabels)
}

func (c *CachedClient) ListWorkflowRuns(ctx context.Context) ([]WorkflowRun, error) {
	c.workflowRunsMu.Lock()
	if c.workflowRunsHasSeen && c.now().Sub(c.workflowRunsAt) < workflowRunsTTL {
		runs := c.workflowRuns
		c.workflowRunsMu.Unlock()
		c.recordCache("list_workflow_runs", true)
		return runs, nil
	}
	haveCached := c.workflowRunsHasSeen
	c.workflowRunsMu.Unlock()
	cond, ok := c.under.(conditionalTracker)
	if !ok {
		c.recordCache("list_workflow_runs", false)
		runs, err := c.under.ListWorkflowRuns(ctx)
		if err != nil {
			return nil, err
		}
		c.stashWorkflowRuns(runs)
		return runs, nil
	}
	// See ListOpenPRs: only revalidate with the stored ETag when the in-memory
	// slot still holds the payload to serve on a 304, else a post-restart 304
	// would surface the nil slot as an empty run list (issue #612).
	prevEtag := ""
	if haveCached {
		prevEtag, _, _, _ = c.mirror.GetETag(forgemirror.WorkflowRunsKey())
	}
	runs, notModified, etag, err := cond.ListWorkflowRunsConditional(ctx, prevEtag)
	if err != nil {
		return nil, err
	}
	if notModified {
		c.recordCache("list_workflow_runs", true)
		c.workflowRunsMu.Lock()
		cached := c.workflowRuns
		c.workflowRunsAt = c.now()
		c.workflowRunsMu.Unlock()
		_ = c.mirror.TouchFetchedAt(forgemirror.WorkflowRunsKey(), c.now())
		return cached, nil
	}
	c.recordCache("list_workflow_runs", false)
	c.stashWorkflowRuns(runs)
	if etag != "" {
		_ = c.mirror.SetETag(forgemirror.WorkflowRunsKey(), etag, c.now())
	}
	return runs, nil
}

// stashWorkflowRuns updates the in-memory ListWorkflowRuns cache slot under
// the mutex; the 304 path serves the cached value, so the in-memory slot is
// what we surface back to the caller when the conditional request comes back
// as Not Modified.
func (c *CachedClient) stashWorkflowRuns(runs []WorkflowRun) {
	c.workflowRunsMu.Lock()
	c.workflowRunsAt = c.now()
	c.workflowRuns = runs
	c.workflowRunsHasSeen = true
	c.workflowRunsMu.Unlock()
}

// RerunFailedJobs forwards to the underlying client and drops the
// ListWorkflowRuns cache so the next poll sees the run's new attempt/status
// (an in-memory hit would otherwise still report the pre-rerun failure and
// checkCIWorkflows would keep retriggering the rerun on every tick until the
// TTL expired).
func (c *CachedClient) RerunFailedJobs(ctx context.Context, runID int64) error {
	if err := c.under.RerunFailedJobs(ctx, runID); err != nil {
		return err
	}
	c.workflowRunsMu.Lock()
	c.workflowRunsHasSeen = false
	c.workflowRuns = nil
	c.workflowRunsMu.Unlock()
	return nil
}

// ListIssueLabelEvents serves the issue's label timeline from the mirror unless
// the issue changed since the timeline was last synced. A forge-side label
// add/remove advances the issue's updated_at (and a self-authored one drops
// this marker outright — see SetLabels), so an unchanged marker means the
// mirrored (append-only) timeline is still complete — and the per-issue
// GET /issues/{n}/events fetch, which paginates the whole event history and was
// the top REST consumer (#628), becomes a zero-call mirror read on the common
// path. On a miss it fetches live, mirrors the events (idempotent append) and
// records the issue's updated_at as the sync marker in forge_etags. The
// underlying ErrLabelTimingUnsupported (non-GitHub) still propagates unchanged.
func (c *CachedClient) ListIssueLabelEvents(ctx context.Context, number int) ([]LabelEvent, error) {
	key := forgemirror.LabelEventsKey(number)
	row, rowErr := c.mirror.GetIssue(number)
	if rowErr == nil {
		if synced, _, ok, _ := c.mirror.GetETag(key); ok && synced == labelEventsSyncMarker(row.UpdatedAt) {
			if rows, err := c.mirror.ListIssueLabelEvents(number); err == nil {
				c.recordCache("issue_label_events", true)
				return trackerLabelEventsFromRows(rows), nil
			}
		}
	}
	c.recordCache("issue_label_events", false)
	events, err := c.under.ListIssueLabelEvents(ctx, number)
	if err != nil {
		return nil, err
	}
	// Mirror the events and stamp the sync marker only when we know the issue's
	// updated_at to compare against next time; append is idempotent, so a
	// re-fetch that overlaps the stored timeline adds nothing.
	if rowErr == nil {
		if err := c.mirror.AppendLabelEvents(number, labelEventRowsFromTracker(events)); err == nil {
			_ = c.mirror.SetETag(key, labelEventsSyncMarker(row.UpdatedAt), c.now())
		}
	}
	return events, nil
}

// labelEventsSyncMarker renders an issue's updated_at as the stable string
// stored in forge_etags under LabelEventsKey and compared on the next read.
func labelEventsSyncMarker(updatedAt time.Time) string {
	return updatedAt.UTC().Format(time.RFC3339)
}

// BranchHeadSHA passes through to the live client. The mirror does not track
// branch tips, and the Runner already memoises the per-tick lookup behind
// ensureCloneCache so each tick contacts the forge once regardless of how many
// per-issue clones are seeded from the cache (issue #449).
func (c *CachedClient) BranchHeadSHA(ctx context.Context, branch string) (string, error) {
	return c.under.BranchHeadSHA(ctx, branch)
}

// AuthenticatedLogin passes through to the live client. mirrorRegistry
// resolves the value once per loop and caches it there, so no memoisation is
// needed here.
func (c *CachedClient) AuthenticatedLogin(ctx context.Context) (string, error) {
	return c.under.AuthenticatedLogin(ctx)
}

// BatchPRStatus forwards to the underlying client and, on success, folds
// every returned PRStatus into the mirror: the PR row is upserted (so an
// incidental GetPR later in the same tick is served from the freshly
// populated mirror) and the CI verdict is cached against the head SHA (so
// any GetCIStatus that escapes the prefetch hits the same TTL window the
// FetchCI reconciler maintains). On a forwarding error the cache is left
// untouched and the error is propagated so the loop can degrade to the
// per-PR path.
func (c *CachedClient) BatchPRStatus(ctx context.Context, nums []int) (map[int]*PRStatus, error) {
	out, err := c.under.BatchPRStatus(ctx, nums)
	if err != nil {
		return nil, err
	}
	for _, st := range out {
		if st == nil {
			continue
		}
		_, _ = c.mirror.UpsertPR(prRowFromStatus(st))
		if st.HeadSHA != "" && st.CIStatus != "" {
			_ = c.mirror.SetCIStatus(st.HeadSHA, st.Head, st.CIStatus)
		}
	}
	return out, nil
}

// ---- writes (forward + write-through + MarkDirty) -------------------------

// EnsureLabel forwards to the underlying client on the first call (per
// process) for a given (name, description) pair, then serves later calls from
// an in-memory cache for labelEnsureBackstop. The loop's per-tick
// ensureLabels pass would otherwise burn ~12 GETs/tick on labels that
// effectively never change, and a webhook-driven busy tick rate can exhaust
// the GitHub 5000/hr primary rate limit on label-ensuring alone (issue #422).
// Keying on the description ensures a code change that updates a label's text
// is picked up immediately, not after the backstop expires.
func (c *CachedClient) EnsureLabel(ctx context.Context, name, description string) error {
	key := name + "\x00" + description
	c.labelMu.Lock()
	last, ok := c.labelEnsured[key]
	fresh := ok && c.now().Sub(last) < labelEnsureBackstop
	c.labelMu.Unlock()
	if fresh {
		c.recordCache("ensure_label", true)
		return nil
	}
	c.recordCache("ensure_label", false)
	if err := c.under.EnsureLabel(ctx, name, description); err != nil {
		return err
	}
	c.labelMu.Lock()
	c.labelEnsured[key] = c.now()
	c.labelMu.Unlock()
	return nil
}

// CheckRepoWriteAccess forwards to the underlying client and caches the
// verdict for accessCheckBackstop, so the loop's per-tick preflight does not
// burn a forge GET on a permission state that effectively never changes. On a
// missing-access verdict the same ErrNoWriteAccess-wrapped error is replayed
// for the window, which means the loop logs the actionable line once per
// backstop window instead of every tick (issue #468).
//
// Past the backstop, the revalidation goes through the conditional-request
// path on GitHub-backed clients: If-None-Match against the stored ETag means
// the typical revalidation is a 304 Not Modified and costs no quota (issue
// #555). The cached verdict is replayed on 304 and replaced on 200.
//
// A 401 seen on any call through the underlying Client since the last
// preflight bypasses the cache, so a token revoked mid-window is classified
// on the next tick rather than up to accessCheckBackstop later.
func (c *CachedClient) CheckRepoWriteAccess(ctx context.Context) error {
	// Any 401 since the last preflight means the cached verdict may be
	// covering a dead token: re-probe so the loop's 401 classification sees it
	// this tick instead of at the end of the backstop window.
	rejected := false
	if ar, ok := c.under.(interface{ TakeAuthRejected() bool }); ok {
		rejected = ar.TakeAuthRejected()
	}
	c.accessMu.Lock()
	if !rejected && c.accessHasSeen && c.now().Sub(c.accessAt) < accessCheckBackstop {
		err := c.accessErr
		c.accessMu.Unlock()
		c.recordCache("check_write_access", true)
		return err
	}
	c.accessMu.Unlock()
	cond, ok := c.under.(conditionalTracker)
	if !ok {
		c.recordCache("check_write_access", false)
		return c.cacheWriteAccessVerdict(c.under.CheckRepoWriteAccess(ctx))
	}
	prevEtag, _, _, _ := c.mirror.GetETag(forgemirror.RepoAccessKey())
	notModified, etag, err := cond.CheckRepoWriteAccessConditional(ctx, prevEtag)
	if notModified && c.accessHasSeen {
		c.recordCache("check_write_access", true)
		c.accessMu.Lock()
		cachedErr := c.accessErr
		c.accessAt = c.now()
		c.accessMu.Unlock()
		_ = c.mirror.TouchFetchedAt(forgemirror.RepoAccessKey(), c.now())
		return cachedErr
	}
	c.recordCache("check_write_access", false)
	verdict := c.cacheWriteAccessVerdict(err)
	// Only persist the ETag once we have a definite verdict cached, so a
	// later 304 has a cached verdict to replay against.
	if etag != "" && (err == nil || errors.Is(err, ErrNoWriteAccess)) {
		_ = c.mirror.SetETag(forgemirror.RepoAccessKey(), etag, c.now())
	}
	return verdict
}

// ForgeTokenExpiry delegates to the underlying client's last-seen forge-token
// expiry (issue #973). The write-access probe above funnels through the same
// Client, so its response header has already refreshed the value; this just
// exposes it through the CachedClient wrapper the daemon actually holds.
func (c *CachedClient) ForgeTokenExpiry() (time.Time, bool) {
	if fe, ok := c.under.(interface {
		ForgeTokenExpiry() (time.Time, bool)
	}); ok {
		return fe.ForgeTokenExpiry()
	}
	return time.Time{}, false
}

// cacheWriteAccessVerdict stamps the in-memory write-access cache with the
// underlying verdict, returning the same error so callers can chain on it.
// Transient probe failures (anything that is not nil or ErrNoWriteAccess) are
// not cached: the next tick should re-probe immediately.
func (c *CachedClient) cacheWriteAccessVerdict(err error) error {
	if err != nil && !errors.Is(err, ErrNoWriteAccess) {
		return err
	}
	c.accessMu.Lock()
	c.accessAt = c.now()
	c.accessErr = err
	c.accessHasSeen = true
	c.accessMu.Unlock()
	return err
}

func (c *CachedClient) SetLabels(ctx context.Context, number int, labels []string) error {
	if err := c.under.SetLabels(ctx, number, labels); err != nil {
		return err
	}
	_ = c.mirror.SetIssueLabels(number, labels)
	// A self-authored label change adds a label event but no longer advances the
	// issue's updated_at (write-through keeps updated_at forge-authoritative — see
	// forgemirror/writethrough.go / issue #1092). Drop the label-events sync marker
	// so the next ListIssueLabelEvents re-fetches the timeline instead of serving
	// the pre-change one; forge-side changes still bust it via updated_at.
	_ = c.mirror.DeleteETag(forgemirror.LabelEventsKey(number))
	_ = c.mirror.MarkDirty(forgemirror.IssueKey(number))
	return nil
}

func (c *CachedClient) CreateComment(ctx context.Context, number int, body string) error {
	if err := c.under.CreateComment(ctx, number, body); err != nil {
		return err
	}
	_ = c.mirror.MarkDirty(forgemirror.CommentsKey("issue", number))
	return nil
}

// CreatePRComment forwards the write and invalidates the PULL-REQUEST comment
// bucket — the whole reason it is separate from CreateComment (issue #1373).
func (c *CachedClient) CreatePRComment(ctx context.Context, prNumber int, body string) error {
	if err := c.under.CreatePRComment(ctx, prNumber, body); err != nil {
		return err
	}
	_ = c.mirror.MarkDirty(forgemirror.CommentsKey("pr", prNumber))
	return nil
}

func (c *CachedClient) UpdateIssueBody(ctx context.Context, number int, body string) error {
	// Skip the live PATCH when the body already matches what the mirror holds.
	// Callers re-render a managed section into the issue body every tick and
	// write it back even when nothing changed; that PATCH is pure waste (it was
	// the #2 forge-API consumer). A no-op write also avoids the MarkDirty below,
	// which is what makes the Reconciler re-GetIssue the issue (#630) — so an
	// unchanged body sync stops generating both a PATCH and a follow-up GET.
	// On a mirror miss/error fall through to the write: never silently skip.
	if row, err := c.mirror.GetIssue(number); err == nil && row.Body == body {
		return nil
	}
	if err := c.under.UpdateIssueBody(ctx, number, body); err != nil {
		return err
	}
	_ = c.mirror.SetIssueBody(number, body)
	_ = c.mirror.MarkDirty(forgemirror.IssueKey(number))
	return nil
}

func (c *CachedClient) UpdatePRBody(ctx context.Context, number int, body string) error {
	if err := c.under.UpdatePRBody(ctx, number, body); err != nil {
		return err
	}
	_ = c.mirror.MarkDirty(forgemirror.PRKey(number))
	return nil
}

// GetPRBody passes through to the live client: the mirror does not store PR
// bodies, and the reconciler in the loop only consults it once per tick per
// PR (right before deciding whether to UpdatePRBody), so caching here would
// not save any forge calls in the common case.
func (c *CachedClient) GetPRBody(ctx context.Context, number int) (string, error) {
	return c.under.GetPRBody(ctx, number)
}

func (c *CachedClient) UpdatePRBase(ctx context.Context, number int, base string) error {
	if err := c.under.UpdatePRBase(ctx, number, base); err != nil {
		return err
	}
	_ = c.mirror.MarkDirty(forgemirror.PRKey(number))
	return nil
}

// UpdatePRBranch forwards to the live client and marks the PR dirty: the
// branch update changes the head SHA, mergeability and merge state, so the
// mirror row must be re-fetched before the next merge decision (issue #970).
func (c *CachedClient) UpdatePRBranch(ctx context.Context, number int) error {
	if err := c.under.UpdatePRBranch(ctx, number); err != nil {
		return err
	}
	_ = c.mirror.MarkDirty(forgemirror.PRKey(number))
	return nil
}

func (c *CachedClient) MergePR(ctx context.Context, number int, method, sha string) error {
	if err := c.under.MergePR(ctx, number, method, sha); err != nil {
		if errors.Is(err, ErrMergeHeadMoved) {
			// The mirrored head is stale: refetch before the next decision.
			_ = c.mirror.MarkDirty(forgemirror.PRKey(number))
			c.invalidateOpenPRs()
		}
		return err
	}
	_ = c.mirror.SetPRState(number, "merged", true)
	_ = c.mirror.MarkDirty(forgemirror.PRKey(number))
	return nil
}

func (c *CachedClient) CloseIssue(ctx context.Context, number int) error {
	if err := c.under.CloseIssue(ctx, number); err != nil {
		return err
	}
	_ = c.mirror.SetIssueState(number, "closed")
	_ = c.mirror.MarkDirty(forgemirror.IssueKey(number))
	return nil
}

func (c *CachedClient) ReopenIssue(ctx context.Context, number int) error {
	if err := c.under.ReopenIssue(ctx, number); err != nil {
		return err
	}
	_ = c.mirror.SetIssueState(number, "open")
	_ = c.mirror.MarkDirty(forgemirror.IssueKey(number))
	return nil
}

// TransferIssue forwards to the live client and marks the source issue dirty:
// after a successful transfer the issue no longer lives in this repo, so the
// mirror row must be re-fetched (the forge reports it as not-found / moved).
func (c *CachedClient) TransferIssue(ctx context.Context, number int, targetOwner, targetRepo string) (string, error) {
	url, err := c.under.TransferIssue(ctx, number, targetOwner, targetRepo)
	if err != nil {
		return "", err
	}
	_ = c.mirror.MarkDirty(forgemirror.IssueKey(number))
	return url, nil
}

func (c *CachedClient) ClosePR(ctx context.Context, number int) error {
	if err := c.under.ClosePR(ctx, number); err != nil {
		return err
	}
	_ = c.mirror.SetPRState(number, "closed", false)
	_ = c.mirror.MarkDirty(forgemirror.PRKey(number))
	c.invalidateOpenPRs()
	return nil
}

// DeleteBranch passes through to the live client. The mirror does not track
// branches, so there is no cache to invalidate.
func (c *CachedClient) DeleteBranch(ctx context.Context, name string) error {
	return c.under.DeleteBranch(ctx, name)
}

func (c *CachedClient) SetPRLabels(ctx context.Context, number int, labels []string) error {
	if err := c.under.SetPRLabels(ctx, number, labels); err != nil {
		return err
	}
	_ = c.mirror.SetPRLabels(number, labels)
	_ = c.mirror.MarkDirty(forgemirror.PRKey(number))
	return nil
}

func (c *CachedClient) CreatePR(ctx context.Context, opts CreatePROpts) (int, string, error) {
	number, url, err := c.under.CreatePR(ctx, opts)
	if err != nil {
		return number, url, err
	}
	_ = c.mirror.MarkDirty(forgemirror.PRKey(number))
	c.invalidateOpenPRs()
	return number, url, nil
}

func (c *CachedClient) CreateIssue(ctx context.Context, title, body string, labels []string) (forges.Issue, error) {
	issue, err := c.under.CreateIssue(ctx, title, body, labels)
	if err != nil {
		return issue, err
	}
	_, _ = c.mirror.UpsertIssue(issueRowFromForge(issue))
	return issue, nil
}

// ---- forgemirror.Fetcher (underlying GETs for the Reconciler) -------------

func (c *CachedClient) FetchIssue(ctx context.Context, n int) (forgemirror.IssueRow, error) {
	i, err := c.under.GetIssue(ctx, n)
	if err != nil {
		if errors.Is(err, forges.ErrNotFound) {
			return forgemirror.IssueRow{}, forgemirror.ErrDeleted
		}
		return forgemirror.IssueRow{}, err
	}
	return issueRowFromForge(i), nil
}

func (c *CachedClient) FetchPR(ctx context.Context, n int) (forgemirror.PRRow, error) {
	d, err := c.under.GetPR(ctx, n)
	if err != nil {
		if errors.Is(err, forges.ErrNotFound) {
			return forgemirror.PRRow{}, forgemirror.ErrDeleted
		}
		return forgemirror.PRRow{}, err
	}
	return prRowFromDetail(d), nil
}

func (c *CachedClient) FetchComments(ctx context.Context, kind string, n int) ([]forgemirror.CommentRow, error) {
	var (
		cs  []forges.Comment
		err error
	)
	if kind == "pr" {
		cs, err = c.under.ListPRComments(ctx, n)
	} else {
		cs, err = c.under.ListIssueComments(ctx, n)
	}
	if err != nil {
		if errors.Is(err, forges.ErrNotFound) {
			return nil, forgemirror.ErrDeleted
		}
		return nil, err
	}
	return commentRowsFromForge(cs), nil
}

// FetchCI resolves PR n's head branch+SHA from the mirror row and computes the
// combined CI verdict via the live client, so a check_run/status webhook
// refreshes the cached verdict. An empty head SHA (PR head not mirrored yet)
// returns empty so the Reconciler skips caching.
func (c *CachedClient) FetchCI(ctx context.Context, n int) (headSHA, branch, status string, err error) {
	row, gerr := c.mirror.GetPR(n)
	if gerr != nil || row.HeadSHA == "" {
		return "", "", "", nil
	}
	status, err = c.under.GetCIStatus(ctx, row.HeadBranch, row.HeadSHA)
	if err != nil {
		if errors.Is(err, forges.ErrNotFound) {
			return "", "", "", forgemirror.ErrDeleted
		}
		return "", "", "", err
	}
	return row.HeadSHA, row.HeadBranch, status, nil
}

func (c *CachedClient) FetchLabelEvents(ctx context.Context, n int) ([]forgemirror.LabelEventRow, error) {
	events, err := c.under.ListIssueLabelEvents(ctx, n)
	if errors.Is(err, ErrLabelTimingUnsupported) {
		return nil, forgemirror.ErrLabelTimingUnsupported
	}
	if err != nil {
		if errors.Is(err, forges.ErrNotFound) {
			return nil, forgemirror.ErrDeleted
		}
		return nil, err
	}
	return labelEventRowsFromTracker(events), nil
}

// ---- forgemirror.ListFetcher (underlying list GETs for ColdSync) ----------

func (c *CachedClient) FetchIssuesByLabel(ctx context.Context, label string) ([]forgemirror.IssueRow, error) {
	cond, ok := c.under.(conditionalIssueLister)
	if !ok {
		issues, err := c.under.ListIssuesByLabel(ctx, label, false)
		if err != nil {
			return nil, err
		}
		return issueRowsFromForge(issues), nil
	}
	// Conditional resync (issue #613): revalidate the label's issue set with the
	// ETag stored beside its already-mirrored rows. A 304 means the set is
	// unchanged, so we upsert nothing and the existing rows stand — no
	// payload-loss across restarts because the rows live in the same SQLite DB
	// as the ETag.
	key := forgemirror.IssueLabelListKey(label)
	prevEtag, _, _, _ := c.mirror.GetETag(key)
	issues, notModified, etag, err := cond.ListIssuesByLabelConditional(ctx, label, prevEtag)
	if err != nil {
		return nil, err
	}
	if notModified {
		c.recordCache("issues_by_label", true)
		_ = c.mirror.TouchFetchedAt(key, c.now())
		return nil, nil
	}
	c.recordCache("issues_by_label", false)
	if etag != "" {
		_ = c.mirror.SetETag(key, etag, c.now())
	}
	return issueRowsFromForge(issues), nil
}

// issueRowsFromForge converts a slice of forge issues to mirror rows.
func issueRowsFromForge(issues []forges.Issue) []forgemirror.IssueRow {
	out := make([]forgemirror.IssueRow, 0, len(issues))
	for _, i := range issues {
		out = append(out, issueRowFromForge(i))
	}
	return out
}

func (c *CachedClient) FetchPRsByLabel(ctx context.Context, label string) ([]forgemirror.PRRow, error) {
	prs, err := c.under.ListPRsByLabel(ctx, label)
	if err != nil {
		return nil, err
	}
	out := make([]forgemirror.PRRow, 0, len(prs))
	for _, p := range prs {
		out = append(out, forgemirror.PRRow{
			Number: p.Number, State: "open", Mergeability: string(MergeableUnknown),
			HeadBranch: p.Head, HeadSHA: p.HeadSHA, HTMLURL: p.HTMLURL, Author: p.Author,
		})
	}
	return out, nil
}

// FetchOpenPRs returns nil: the Tracker interface has no "list all open PRs"
// primitive, so cold start seeds PRs by label only; other open PRs populate
// lazily via FindPRByBranchPrefix (questions.md #8).
func (c *CachedClient) FetchOpenPRs(_ context.Context) ([]forgemirror.PRRow, error) {
	return nil, nil
}
