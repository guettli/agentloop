## Context

Each tick currently re-fetches forge state from scratch. The hot paths are in `internal/loop` and include `ListIssuesByLabel` (per prompt × per relevant label), `ListIssueComments`, `GetIssue`, `GetPR`, `GetCIStatus`, `ListWorkflowRuns`, and `ListIssueLabelEvents` (`internal/tracker/tracker.go:97`). Webhooks (`webhook.go`, `internal/webui/webhook.go`) are verified and used only as a wake signal — the payload is discarded and the tick re-discovers state. There is no DB today: `go.mod` has no SQL/ORM dependency; the only persistence is per-issue key/value files in `internal/meta` and JSON files in `internal/webui/store`.

With ~50 issues × 3 prompts × multiple label queries per tick, a single tick can spend 150+ API calls before doing any real work. Webhook fan-out makes this worse: a label change triggers a tick that re-scans the entire world.

## Feasibility verdict

A full Kubernetes-informer-style mirror is **feasible but disproportionate** for agentloop's current scale and architecture. Two specific frictions:

1. **Source of truth is the forge, not the DB.** Unlike a Kubernetes controller (where the apiserver is the only writer), GitHub/Forgejo emit webhooks with at-least-once semantics that can be **lost** (delivery failures, restarts before subscription, instances behind NAT). An informer-style design requires a reliable resync loop anyway, which means the periodic full fetch comes back.
2. **The `tracker.Tracker` interface is the natural cut point.** Whatever we build should live behind it so the loop logic is unchanged and the fake (`internal/tracker` tests) keeps working.

Recommendation: skip the DB mirror and tier the cheaper alternatives. Details below.

## Alternatives

### A. Status quo (no cache)
- **Pro:** simplest; no consistency bugs; forge is always authoritative.
- **Con:** linear API growth with `issues × prompts × tick_rate`; webhook storms amplify cost.

### B. Per-tick in-memory dedupe in a `tracker.Tracker` decorator
A `cachingTracker` that wraps the real one for the lifetime of a single tick, memoising `GetIssue`, `ListIssueComments`, `ListIssuesByLabel(label)`, `GetCIStatus(branch, sha)`.
- **Pro:** smallest diff; no new dependency; cuts the obvious duplicate calls (`GetIssue` is called after every mutation, `GetCIStatus` is re-asked for the same sha by multiple prompts). Fully reversible.
- **Con:** does nothing across ticks; webhook-triggered ticks still pay full cost.

### C. ETag / `If-Modified-Since` conditional requests
GitHub does not count `304 Not Modified` responses against the primary rate limit. Add an ETag store (in-process map keyed by URL) inside the `git-pkgs/forge` GitHub client; pass `If-None-Match` and treat 304 as "use cached body."
- **Pro:** forge-native; large win on `ListIssuesByLabel` and `ListIssueComments` when nothing changed; survives across ticks; trivially correct.
- **Con:** requires an upstream change in `git-pkgs/forge` (not just this repo). Forgejo/Gitea support is uneven. Doesn't reduce *latency*, only quota.

### D. Process-lifetime in-memory mirror + webhook invalidation
Same as B but the cache lives across ticks in the long-running `scheduler` process. Webhook handler parses the event payload and either updates or invalidates the affected entry (issue, PR, comment list, label set, workflow runs).
- **Pro:** captures most of the DB-mirror benefit without persistence overhead; aligns with the existing scheduler-as-leader model (only the leader holds the cache); cache loss on restart is recoverable (next tick repopulates).
- **Con:** webhook is not the only writer — the loop itself mutates labels, body, and comments — so every `tracker` write path also needs to update the cache. Memory grows with watched-issue count (acceptable: O(thousands)).

### E. Persistent DB mirror (the proposed approach)
Add SQLite (`modernc.org/sqlite`, pure-Go, no cgo) under `internal/store`, schema for `issues`, `prs`, `comments`, `label_events`, `workflow_runs`, plus an `etag` column. Periodic full resync + webhook-driven incremental updates. The `Tracker` reads from the DB; writes go through the forge then update the DB.
- **Pro:** survives restarts; enables ad-hoc queries, history, and the Web-UI getting "free" state without API calls; matches the informer model the issue author has in mind.
- **Con:** largest blast radius — schema migrations, two-writer consistency (loop mutations and webhook events race), back-pressure on cold start (initial sync of N issues), and a new failure mode (stale cache → wrong decision). For a single-leader process watching one repo, the persistence buys little over option D.

### F. Switch to the GitHub GraphQL API for the hot reads
Replace several REST calls per issue (issue + labels + comments + PR + CI) with one GraphQL query.
- **Pro:** dramatic reduction in calls per tick without any caching; one round-trip per issue instead of five. Same correctness model as today.
- **Con:** Forgejo/Gitea don't speak GitHub's schema; would need a parallel implementation in the forge abstraction. GraphQL points still count toward a quota.

### G. Move from polling to event-only reaction
Stop scanning by label each tick; rely on the webhook payload to decide which single issue to reconcile, and run a coarse resync only on a long timer (e.g. hourly).
- **Pro:** by far the biggest reduction in fetches; matches what webhooks were designed for.
- **Con:** requires reworking the loop's "find all issues with label X" entry points; mis-delivered webhooks cause missed work until the resync timer fires; harder to reason about in tests.

### H. Tracker request coalescing (singleflight)
Wrap the tracker in `golang.org/x/sync/singleflight` so concurrent identical reads (across goroutines within a tick) share one in-flight call.
- **Pro:** trivial; safe; complements B.
- **Con:** only helps when there is in-tick concurrency; the loop today is largely sequential per prompt.

## Recommended path (incremental, low-risk)

1. **Land B + H first** (`internal/tracker/caching.go`, a `Tracker` decorator with a per-tick map and singleflight). Measure call reduction with the existing metrics package — this is the cheapest win and the diff is small.
2. **If the numbers still hurt, add D** (lift the cache to scheduler lifetime, parse webhook payloads in `webhook.go` to invalidate entries). Keep the cache strictly in-process; no DB.
3. **Push C upstream into `git-pkgs/forge`** in parallel — orthogonal to 1 and 2, and free quota.
4. **Defer E and G.** Re-evaluate only if (a) watched-issue counts grow past O(10⁴) per leader, or (b) the Web-UI needs server-side queryable forge state.

## Out of scope for this plan

- Cross-leader cache sharing (current model is single-leader via Lease).
- Bulk import of historical state into a queryable warehouse.
- Forge-specific quirks beyond what `git-pkgs/forge` already abstracts.

## Open questions for reviewers

- Are there observed quota incidents today, or is this preventative? That decides whether to start at step 1 or jump to step 2.
- Is the Web-UI expected to grow read paths that benefit from a queryable mirror? If yes, E becomes more attractive.
- Should the cache decorator live in `internal/tracker` (alongside the interface) or in `internal/loop` (as a loop-owned concern)?
