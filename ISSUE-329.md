# Plan — Issue #329: Persistent DB mirror of Forge

## Goal

Add a SQLite-backed mirror of the read-only forge state the loop, webhook receiver and Web UI
already fetch from GitHub on every tick. The mirror is the new source of truth for read-paths; forge
calls become "refresh-on-miss / refresh-on-webhook" instead of "fetch every tick". Mirror lives on
the daemon Pod's persistent volume so a restart re-uses cached state.

A webhook is treated as a pure **cache-invalidation hint**: it marks the affected resource dirty and
a single reconciler re-fetches it through the forge. Webhook payload bodies are never decoded into
mirror rows. This makes the **forge GET the only writer of authoritative state**, so the system has
one writer, not two — the consistency model below follows from that choice.

Out of scope: writes to the forge (label moves, comments, merges) stay direct via `internal/tracker`
— the mirror only models read state. Branches, commits, code review threads are out of scope (the
issue's section E names exactly five tables).

## Package layout

New package: `internal/forgemirror/`

```
internal/forgemirror/
  mirror.go          // type Mirror, Open(dir), Close, schema migrate hook
  schema.go          // embedded CREATE TABLE + migration steps
  schema_test.go
  issues.go          // UpsertIssue, GetIssue, ListIssuesByLabel
  prs.go             // UpsertPR, GetPR, ListPRsByLabel, FindPRByBranchPrefix
  comments.go        // ReplaceComments(issueOrPR), ListIssueComments, ListPRComments
  label_events.go    // AppendLabelEvent, ListIssueLabelEvents
  workflow_runs.go   // UpsertWorkflowRun, ListWorkflowRuns, LatestRunPerWorkflow
  etag.go            // GetETag(resourceKey), SetETag(resourceKey, etag, fetchedAt)
  sync.go            // ResyncIssue(ctx, tracker, n), ResyncPR(...), ColdSync(...)
  keys.go            // type ResourceKey + constructors: IssueKey(n), PRKey(n), PRCIKey(n), CommentsKey(kind,n)
  dirty.go           // MarkDirty(key), dirty_queue CRUD, due() selection
  reconcile.go       // Reconciler goroutine: drain dirty_queue, GET -> UpsertX, fan SSE keys
  testdata/
  *_test.go
```

Driver: `modernc.org/sqlite` (pure-Go, registered as `sqlite`). Add to `go.mod` as the only new dep.

Mirror file location: `<DataDir>/<loop-name>/forge.db`. One DB per loop, matching today's per-loop
`<DataDir>/<loop-name>/issues/NNNN.meta/` partitioning, so a multi-loop daemon never has two loops
writing one DB. Open with
`?_pragma=journal_mode(wal)&_pragma=foreign_keys(on)&_pragma=busy_timeout(5000)`.

## Schema (v1)

```sql
CREATE TABLE meta_schema (version INTEGER NOT NULL);  -- single row

CREATE TABLE issues (
  number       INTEGER PRIMARY KEY,
  title        TEXT NOT NULL,
  body         TEXT NOT NULL,
  state        TEXT NOT NULL,         -- "open" | "closed"
  author       TEXT NOT NULL,
  html_url     TEXT NOT NULL,
  labels_json  TEXT NOT NULL,         -- JSON array of label names (snapshot)
  updated_at   TEXT NOT NULL,         -- forge updated_at (RFC3339)
  fetched_at   TEXT NOT NULL,         -- when we last refreshed this row
  etag         TEXT                   -- forge ETag, NULL if unknown
);
CREATE INDEX issues_labels    ON issues(state);
CREATE INDEX issues_updated   ON issues(updated_at);

CREATE TABLE prs (
  number       INTEGER PRIMARY KEY,
  state        TEXT NOT NULL,         -- "open" | "closed" | "merged"
  merged       INTEGER NOT NULL,      -- 0/1
  mergeability TEXT NOT NULL,         -- "unknown" | "yes" | "no"
  head_branch  TEXT NOT NULL,
  head_sha     TEXT NOT NULL,
  base_branch  TEXT NOT NULL,
  html_url     TEXT NOT NULL,
  labels_json  TEXT NOT NULL,
  updated_at   TEXT NOT NULL,
  fetched_at   TEXT NOT NULL,
  etag         TEXT
);
CREATE INDEX prs_head_branch ON prs(head_branch);
CREATE INDEX prs_state       ON prs(state);

CREATE TABLE comments (
  id           INTEGER PRIMARY KEY,   -- forge comment id (stable per repo)
  parent_kind  TEXT NOT NULL,         -- "issue" | "pr"
  parent_num   INTEGER NOT NULL,
  author       TEXT NOT NULL,
  body         TEXT NOT NULL,
  created_at   TEXT NOT NULL,
  updated_at   TEXT NOT NULL,
  fetched_at   TEXT NOT NULL
);
CREATE INDEX comments_parent ON comments(parent_kind, parent_num, created_at);

CREATE TABLE label_events (
  -- (issue, created_at, name, action) is the natural key; an explicit PK keeps inserts cheap
  rowid_       INTEGER PRIMARY KEY AUTOINCREMENT,
  issue_num    INTEGER NOT NULL,
  name         TEXT NOT NULL,
  action       TEXT NOT NULL,         -- "labeled" | "unlabeled"
  created_at   TEXT NOT NULL,
  UNIQUE(issue_num, created_at, name, action)
);
CREATE INDEX label_events_issue ON label_events(issue_num, created_at);

CREATE TABLE workflow_runs (
  -- One row per (workflow_id, head_sha): only the latest run per workflow per
  -- commit is kept, matching tracker.GetCIStatus's "first seen wins" logic.
  workflow_id   INTEGER NOT NULL,
  workflow_name TEXT NOT NULL,
  head_sha      TEXT NOT NULL,
  branch        TEXT NOT NULL,
  run_id        INTEGER NOT NULL,
  status        TEXT NOT NULL,        -- "queued" | "in_progress" | "completed"
  conclusion    TEXT NOT NULL,        -- "" until completed
  html_url      TEXT NOT NULL,
  fetched_at    TEXT NOT NULL,
  PRIMARY KEY (workflow_id, head_sha)
);
CREATE INDEX workflow_runs_sha ON workflow_runs(head_sha);

CREATE TABLE forge_etags (
  -- One row per high-level GET we cache the conditional-request ETag for.
  -- resource_key is a stable string like "issues/142" or "pulls/142/comments".
  resource_key TEXT PRIMARY KEY,
  etag         TEXT NOT NULL,
  fetched_at   TEXT NOT NULL
);

CREATE TABLE dirty_queue (
  -- A webhook marks a resource dirty here; the Reconciler drains it via a forge GET.
  -- Persisted (not in-memory) so a crash between "marked" and "reconciled" loses nothing.
  resource_key TEXT PRIMARY KEY,         -- "issues/142", "pulls/77", "pulls/77/ci", "issues/142/comments"
  dirty_at     TEXT NOT NULL,            -- first mark since last reconcile = the debounce anchor
  attempts     INTEGER NOT NULL DEFAULT 0,  -- bumped on GET failure, drives exponential backoff
  last_error   TEXT
);
CREATE INDEX dirty_queue_due ON dirty_queue(dirty_at);
```

Migrations are sequential numbered files (`schema_v1.sql`, `schema_v2.sql`, …) embedded via
`//go:embed`. `Mirror.Open` reads `meta_schema.version`, runs missing steps in a transaction,
commits. A schema version newer than the binary is a fatal error (no downgrades).

## Single-writer reconciliation

Only one path writes authoritative row state: a **forge GET**. The webhook receiver never decodes
payload bodies into rows — it extracts the affected resource key(s) and marks them dirty (see
*Wiring into the webhook receiver*). A single per-loop **Reconciler** goroutine owns every mutation
of the DB and turns dirty keys into `GET → UpsertX`. This collapses the old two-writer problem:
there are no longer two sources of different ages racing to write the same row, so the elaborate
`updated_at` merge is no longer the load-bearing mechanism — it survives only as cheap insurance.

- **One writer.** All mutations — Reconciler refreshes, `CachedClient` miss-fills, the loop's own
  post-mutation refresh, `ColdSync` — funnel through the Reconciler's inbox channel. Writes are
  serialized by construction: no write-lock contention, no `BEGIN IMMEDIATE` ceremony for
  write-vs-write. Multi-row updates (`ReplaceComments`) still run in a single transaction so
  concurrent **readers** (WebUI, decision-path reads) never observe a torn snapshot. WAL keeps those
  readers lock-free.
- **`updated_at` guard, kept as insurance.** A slow in-flight GET can still return a snapshot older
  than one a later GET already wrote. `UpsertIssue`/`UpsertPR` keep the `incoming.updated_at >=
  existing.updated_at` check so an out-of-order response can't regress a row — now a one-line safety
  net rather than the core consistency design.
- `ReplaceComments(parentKind, parentNum, slice)` does `DELETE … WHERE parent_kind=? AND
  parent_num=?` + bulk insert in one transaction; it is written only from a comments-list GET, never
  from a single webhook delta.
- `AppendLabelEvent` stays idempotent on `UNIQUE(issue_num, created_at, name, action)`, and
  `UpsertWorkflowRun` keys on `(workflow_id, head_sha)` — both fed only from GET results.

### The dirty queue and the Reconciler

`MarkDirty(key)` inserts a `dirty_queue` row, or — if the key is already queued — leaves `dirty_at`
untouched so a burst stays anchored to its first event. The Reconciler wakes on a short ticker
(~100ms) and processes every row where `now >= dirty_at + debounce` (debounce ≈ 250ms):

1. conditional GET (`If-None-Match` from `forge_etags`); a 304 just promotes `fetched_at`;
2. `UpsertX` the decoded result (the single write site);
3. delete the `dirty_queue` row and hand the key to the SSE broker so the dashboard repaints.

A GET failure bumps `attempts`, records `last_error`, and pushes `dirty_at` forward by an
exponential backoff — the bit stays set, so reconciliation is **self-healing**: a forge outage
delays an update, it never drops one. A burst of N events on one resource collapses to a single GET.
Worst-case mirror/dashboard latency for a change is `debounce + ticker + RTT` (~0.4–0.8s) — the
agreed trade for deleting all webhook payload parsing.

**Single writer, concurrent GETs.** "One writer" constrains *writes*, not network calls. When many
keys come due at once the Reconciler fetches them with bounded concurrency (a small worker pool);
only the `UpsertX` write funnels through the inbox channel and is serialized. So a backlog drains at
forge-latency-in-parallel, not one RTT at a time, while the single-writer invariant holds.

**Startup drain.** The `dirty_queue` lives on the PV and survives a crash between "marked" and
"reconciled". On `Open`, the Reconciler immediately processes any pre-existing rows, skipping the
debounce (they are already aged), so a hint accepted just before a restart is not lost. This runs
alongside `ColdSync`.

**Typed keys.** A resource key string (`pulls/77/ci`) is referenced in four places — webhook
extraction, `dirty_queue`, `forge_etags`, and the read-freshness checks. To keep those from
drifting, `keys.go` defines a `ResourceKey` type with constructors (`IssueKey`, `PRKey`, `PRCIKey`,
`CommentsKey`); the raw string never appears outside it.

## Wiring into the tick loop

The mirror sits **behind** `tracker.Tracker`, not in front of it. Two changes:

1. Introduce `tracker.CachedClient` (new file `internal/tracker/cached.go`) that wraps a
   `*tracker.Client` plus a `*forgemirror.Mirror` and implements the same `Tracker` interface. Read
   methods consult the mirror first; on miss / expired row they call through to the underlying
   client and `UpsertX` the result. Write methods (`SetLabels`, `CreateComment`, `UpdateIssueBody`,
   `MergePR`, `CloseIssue`, `ClosePR`, `SetPRLabels`, `EnsureLabel`, `CreatePR`, `CreateIssue`,
   `UpdatePRBody`) forward to the underlying client and then wait up to **3000ms** for the expected
   webhook refresh before falling back to a direct GET + `UpsertX`, so the loop's own mutation is
   observable on the next read without paying an unnecessary GET when the webhook lands promptly.
2. `daemon.go` builds one `CachedClient` per loop and passes it where `tracker.New` is used today.

Freshness rules per read (initial values, tuned via constants in `cached.go`):

| Method | Mirror serve-from-cache condition |
|---|---|
| `GetIssue` | row exists AND `fetched_at` within `maxRowAge`; otherwise refresh |
| `ListIssuesByLabel` | mirror serves the list when the label snapshot is present and `fetched_at` is within `maxRowAge`; otherwise refresh and repopulate the label snapshot |
| `GetPR` | row exists AND `mergeability != "unknown"` AND `fetched_at` within `maxRowAge`; otherwise refresh (matches today's "re-poll on unknown" behaviour) |
| `ListIssueComments` | snapshot of (issue,N) exists, `issues/N/comments` is **not** in `dirty_queue`, and was fetched within last 60s; otherwise refresh |
| `ListPRComments` | analogous |
| `GetCIStatus` | rows for `head_sha` exist, `pulls/N/ci` is **not** dirty, AND any incomplete run was re-fetched within 30s; otherwise refresh |
| `ListIssueLabelEvents` | row count for issue ≥ 1 AND `issues/N` is **not** dirty; otherwise refresh |
| `FindPRByBranchPrefix` | scan `prs` table — authoritative once the Reconciler has populated it; fall back to forge list when no row matches |

**Lost-webhook backstop (`maxRowAge` = 30min).** Webhooks are at-most-once: a dropped
`issues`/`pull_request` delivery would otherwise leave a cached row stale until the next restart's
`ColdSync`. Every per-row serve-from-cache condition therefore also requires `fetched_at` within
`maxRowAge` (30min). A row past that age is treated as a miss and refreshed even with no webhook
activity, so the mirror is self-correcting against dropped hints. `ListIssuesByLabel` is treated the
same way: it comes from the mirror when the cached label snapshot is fresh, and falls back to a GET
when it is stale. The shorter per-method windows (60s comments, 30s CI) still apply on top —
`maxRowAge` is only the outer bound.

Invalidation is otherwise uniform: a key present in `dirty_queue` means "the Reconciler will refresh
this within a debounce window," so a cache read for a dirty key falls through to a direct refresh
instead of waiting. The "snapshot fetched_at" gate is stored per resource in `forge_etags` (re-used
as a generic last-refresh ledger, not just ETags). When the forge supports conditional requests
(GitHub: `If-None-Match` + ETag), the GET sends it; a 304 promotes `fetched_at` without re-decoding
the body.

Post-write freshness window: after a write, the mirror waits up to 3000ms for the webhook-driven
refresh to arrive before forcing the GET itself. The write path still remains correct if the webhook
never shows up; the wait only avoids duplicate work when the webhook is on time.

Decision-path reads (`GetPR` on unknown mergeability, `GetCIStatus` while runs are pending, the
snapshot-diff `ListIssueComments`) never wait on the debounce: they call the Reconciler
synchronously for an immediate GET so a label move or merge is never gated on an eventual reconcile.

## Wiring into the webhook receiver

`internal/webhook` already classifies and verifies. It gains one small, forge-specific helper,
`webhook.ResourceKeys(ev webhook.Event, body []byte) []ResourceKey`, that pulls only the
**identity** of what changed out of the verified envelope — issue number, PR number, head SHA —
never the full state. The webhook HTTP handler in `internal/webui/webhook.go` calls it,
`m.MarkDirty(key)` for each key, then fires the existing "wake the tick loop" signal. No row writes
happen on the webhook path; the Reconciler does the GET shortly after.

Key extraction (the closed set, matching `webhook.relevantEvents`):

| Webhook | Dirty key(s) |
|---|---|
| `issues` (any action) | `issues/{n}` |
| `issue_comment` | `issues/{n}/comments` (or `pulls/{n}/comments` for a PR comment) |
| `pull_request` | `pulls/{n}` |
| `check_run`, `check_suite`, `workflow_run` | `pulls/{n}/ci`, resolved from head SHA / branch in the envelope |
| `status` | `pulls/{n}/ci` resolved by matching the payload SHA against `prs.head_sha`; if no open PR matches (e.g. a push to a branch with no PR) the hint is dropped — nothing to mirror |
| GitLab/Gitea `issue`/`merge_request`/`note`/`pipeline` | the same keys — ~10 lines of envelope field access per forge, no per-field state mapping |

Because the handler reads only identity fields, a payload-shape surprise degrades to "no key found →
log and still wake the loop": there is no half-applied row to corrupt, and the next reconcile (or
`ColdSync`) is authoritative regardless. This deletes the entire `webhook_apply.go` /
`webhook_apply_gitlab.go` field-mapping surface and its golden-payload test corpus — the heaviest,
most forge-coupled part of the original plan.

## Cold-start sync

`Mirror.ColdSync(ctx, t tracker.Tracker, allowlistLabels []string)` is called once at daemon start
per loop. It:

1. `ListIssuesByLabel` for each label the loop cares about (input + output labels from
   `config.Loop.Prompts`, plus `SupervisorLabel`, plus the plan-PR label) and `UpsertIssue` for
   each.
2. `ListPRsByLabel(PlanPRLabel)` + open PRs from the input branch prefix list, `UpsertPR` each.
3. No backfill of comments / label events / workflow runs — those load lazily on first read. The
   cold-sync goal is "any list-by-label query post-restart returns the same set as before"; per-row
   history can wait for the first read.

ColdSync runs serially before `Runner.Process` is allowed to start its first tick. A failure logs
and the daemon still starts (mirror just stays empty and behaves like a passthrough on the first
read of each row); a hard fail-closed would tie daemon liveness to a forge availability spike, which
the loop is otherwise designed to tolerate.

## Web UI read path

The Web UI currently inspects the on-disk meta dirs and asks `tracker.Tracker` for nothing (it is
read-only against the filesystem). The mirror unlocks one new use case: showing forge truth (issue
title/body/labels, PR status, comment counts) without an API call.

Phase 2 (separate PR, listed here so the design accommodates it): `internal/webui/data.go` gets an
optional `*forgemirror.Mirror` and merges the row data into `IssueView` / per-issue page. The
`apiv1` package gets `/api/v1/forge/issues/{n}` and `/api/v1/forge/prs/{n}` endpoints reading
directly from the mirror. The SSE broker fans the Reconciler's drained dirty keys to subscribers as
a new `forge` event name.

This PR (#329) only adds the package and wires it behind `CachedClient` and the webhook receiver.
The Web UI read-out is a follow-up PR so review surface stays manageable.

## Failure modes & guardrails

- **Stale-mirror-causing-wrong-decision** (the issue's stated worst case): `CachedClient` always
  re-fetches on the methods the loop uses to make terminal decisions — `GetPR` when mergeability is
  unknown, `GetCIStatus` when any run is pending, `ListIssueComments` for the snapshot diff in
  `internal/loop/snapshot.go`. Decisions that lead to label moves or merges never trust a stale row.
- **Schema migration mid-deploy**: the mirror file lives on the persistent volume; a binary that
  requires v2 against a v1 file runs migration on `Open`. A binary that finds v3 against its v2
  expectation refuses to start (operator must roll forward, not back).
- **Cold start back-pressure**: ColdSync paginates with `Per-Page=100` and respects the GitHub
  `Retry-After` header through the forge library's existing retry layer. For a loop with N=10k
  issues this is ~100 API calls; the daemon starts processing immediately after these complete
  (typically <30s for a healthy quota).
- **DB corruption**: any open/migrate/integrity error logs `forgemirror: DB unreadable, falling back
  to passthrough` and `CachedClient` swaps in a no-op mirror so the daemon stays up. Operator
  action: delete `forge.db` to force a fresh ColdSync.
- **Disk pressure**: comments + label_events grow unboundedly on a busy repo. A background
  `Mirror.Compact(ctx)` (called from the existing per-loop cleanup tick in `internal/loop/cleanup`)
  deletes comments older than 90 days for issues whose state is `closed`, plus `VACUUM` once per 7
  days.
- **Webhook storm / reconcile backlog**: because a webhook only marks dirty, a flood can't
  write-amplify the DB — coalescing caps work at one GET per resource per debounce window. If GETs
  can't keep up (quota throttle, forge slow), `dirty_queue` simply grows; `dirty_queue_depth`
  exposes it and the per-key exponential backoff bounds retry pressure. No update is lost — the
  worst case is staleness, which the decision-path synchronous reconcile still protects against.

## Telemetry

Add counters to `internal/metrics`:

- `forgemirror_hit_total{kind}` / `forgemirror_miss_total{kind}` — per read method, lets the
  operator see the cache hit rate.
- `forgemirror_dirty_marked_total{event}` — webhook hints accepted (per webhook event type).
- `forgemirror_reconcile_total{kind,result}` — Reconciler GETs; `result` is `ok|not_modified|error`.
- `forgemirror_dirty_queue_depth` — gauge of un-drained `dirty_queue` rows. Together with the
  reconcile error rate, the health signal for the hint→reconcile path: a rising depth means GETs
  aren't keeping up (quota throttle or forge slowness).
- `forgemirror_resync_seconds` — histogram of ColdSync duration per loop.

## Tests

- `mirror_test.go` — open / migrate / round-trip per table, including the `updated_at` monotonic
  guard.
- `reconcile_test.go` — `MarkDirty` enqueues; a burst on one key coalesces to a **single** GET after
  the debounce; a failing GET bumps `attempts` and retries with backoff while leaving the bit set;
  the `dirty_queue` row survives a `Close`/`Open` cycle and is drained on the next `Open` ignoring
  the debounce (crash-safety + startup drain).
- `keys_test.go` (new in `internal/webhook/`) — small fixtures map GitHub/GitLab/Gitea envelopes to
  the expected resource keys; a malformed envelope yields no key and no panic.
- `cached_test.go` (new in `internal/tracker/`) — verifies hit-through, miss-then-fetch, dirty-key
  fall-through, a row past `maxRowAge` refreshing with no webhook (lost-hint backstop), and
  "decision methods reconcile synchronously" guarantees with a fake tracker.
- `coldsync_test.go` — N=500 issues pages through a fake tracker; asserts no duplicate UPSERTs and
  total wall-time bound.
- Existing `internal/loop/*_test.go` continue to pass with `Runner.Tracker` set to a `CachedClient`
  over a fake — already proves end-to-end behaviour is unchanged.

## Rollout

Commits, in order (one per PR-style commit per AGENTS.md):

1. `feat(forgemirror): add package skeleton + sqlite open/migrate (v1 schema)`
2. `feat(forgemirror): issues, prs, comments, label_events, workflow_runs CRUD`
3. `feat(webhook): ResourceKeys identity extraction (GitHub + GitLab/Gitea)`
4. `feat(forgemirror): dirty_queue + Reconciler (GET-on-dirty, debounce, backoff)`
5. `feat(forgemirror): ColdSync + per-resource ETag/fetched-at ledger`
6. `feat(tracker): CachedClient wrapping forge calls with the mirror`
7. `feat(daemon): wire CachedClient + Reconciler + ColdSync per loop`
8. `feat(metrics): forgemirror hit/miss/reconcile counters`
9. `feat(forgemirror): Compact() + 90d retention for closed-issue comments`

Each commit ships with its own tests so the series can land incrementally. No feature flag — the
mirror is non-optional once committed; the failure-mode "fallback to passthrough" provides the
safety valve.

## Open questions (for inline review)

- Per-loop DB vs one process-wide DB? Picked per-loop here to match the existing per-loop data dir
  partitioning; flag if you'd prefer one DB and `loop_name` columns.
  A: Yes, one DB per loop (connected forge repo)
- 90-day retention threshold for closed-issue comments — too aggressive? Too lenient?
  A: Yes, good.
- Should `ListIssuesByLabel` keep using the mirror for label snapshots, or should it always fall
  back to a forge GET once the cache ages past `maxRowAge`? The current plan is mirror-first with
  `maxRowAge` as the safety bound.
  A: yes, sounds good.
- Debounce window (≈250ms) and Reconciler ticker (≈100ms): right balance of dashboard freshness vs.
  GET coalescing? These are single constants in `reconcile.go`, easy to tune from the
  `forgemirror_reconcile_total` rate once it runs on a busy repo.
  A: sounds good.
- For GitLab/Gitea: with payloads no longer decoded into rows, label-event timestamps now always
  come from the forge GET. Is the existing `tracker.ErrLabelTimingUnsupported` fallback enough, or
  do we still want webhook-arrival times synthesized to unlock the `resolveMultiLoop` ordering path
  on non-GitHub forges?
  A: The fallback is enough. Keep `ErrLabelTimingUnsupported` as the non-GitHub path and do not
  synthesize webhook-arrival timestamps; the mirror should stay GET-authoritative, and the existing
  pre-timing `resolveMultiLoop` behavior is the safe default when timing data is unavailable.
