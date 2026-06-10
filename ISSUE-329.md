# Plan — Issue #329: Persistent DB mirror of Forge

## Goal

Add a SQLite-backed mirror of the read-only forge state the loop, webhook receiver and Web UI
already fetch from GitHub on every tick. The mirror is the new source of truth for read-paths: **the
read path never issues a forge GET** — every read is served from the mirror. All forge GETs are owned
by the Reconciler (driven by webhook hints and by loop-emitted hints for pending state) and by
`ColdSync` at startup. Mirror lives on the daemon Pod's persistent volume so a restart re-uses cached
state.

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
  sync.go            // ResyncIssue(ctx, tracker, n), ResyncPR(...), ResyncLists(...), ColdSync(...)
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

- **One writer.** All mutations — Reconciler refreshes (webhook- and loop-driven), the loop's own
  post-mutation write-through (`UpsertX` from the mutation response), `ColdSync` — funnel through the
  Reconciler's inbox channel. Reads never write. Writes are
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
   `*tracker.Client` plus a `*forgemirror.Mirror` and implements the same `Tracker` interface.
   **Reads never issue a forge GET** — every read method is served purely from the mirror. The mirror
   is filled only by the Reconciler (dirty-driven) and `ColdSync`; the read path is a pure consumer.
   The consistency model is therefore **eventual**: a read observes whatever the most recent
   reconcile wrote, which may lag the forge by one debounce + reconcile cycle. Write methods
   (`SetLabels`, `CreateComment`, `UpdateIssueBody`, `MergePR`, `CloseIssue`, `ClosePR`,
   `SetPRLabels`, `EnsureLabel`, `CreatePR`, `CreateIssue`, `UpdatePRBody`) forward to the underlying
   client; the forge's mutation response **is** authoritative state, so the write path `UpsertX`es
   straight from that response (still single-writer — the write owns its own GET-free populate),
   making the loop's own mutation observable on the very next read with no extra fetch and no wait on
   a webhook. Processing of one issue is sequential, so read-your-own-writes holds within a tick.
2. `daemon.go` builds one `CachedClient` per loop and passes it where `tracker.New` is used today.

There is **no per-read freshness gate and no `maxRowAge`**: a read returns the current mirror row
unconditionally (or empty if the Reconciler/ColdSync hasn't populated it yet). Freshness is entirely
the Reconciler's job, driven by two hint sources:

- **Webhooks** mark the affected key dirty (steady-state path).
- **The loop itself** marks a key dirty when it is actively *polling a pending transition* it did not
  write — see "Loop-driven reconciles" below.

**Why eventual consistency is safe here.** The reads that lead to terminal decisions (a label move,
a merge) are either reading the loop's own just-written state (covered by write-through `UpsertX`
above) or polling for an external transition, where being one reconcile-cycle behind only delays the
decision by a tick, never corrupts it. We explicitly accept that a decision may act on data up to one
reconcile cycle old.

### Loop-driven reconciles (replacing read-time GETs for pending state)

Some state the loop waits on changes on the forge side with no write of our own to anchor a wait:
CI completion and PR mergeability. Two forge realities make webhooks alone insufficient here: a
`check_run`/`workflow_run`/`status` delivery can drop (leaving CI stuck at `in_progress`), and
GitHub frequently sends **no event at all** for mergeability transitioning `unknown → known`.

So the active poll loops drive their own reconciles instead of trusting a webhook: on each poll
iteration where it is still waiting, `pollCIGates` calls `MarkDirty(PRCIKey(n))` and the
`GetPR`-on-unknown-mergeability path calls `MarkDirty(PRKey(n))`. The Reconciler then GETs on its
normal tick and the next poll reads the fresh row. This keeps the "reads never GET" invariant (the
GET is the Reconciler's, dirty-driven) while making pending-state polling self-healing against a
dropped webhook — the loop keeps nudging until it observes the transition.

`FindPRByBranchPrefix` scans the `prs` table and is authoritative once ColdSync/Reconciler have
populated it; it returns no match (not a forge fallback) when no row matches.

**Lost-webhook backstop: startup `ColdSync` + hourly resync.** Webhooks are at-most-once. With no
read-time refresh, a dropped hint for a resource the loop is *not* actively polling would otherwise
leave its row stale until the next daemon restart. The one case that matters in practice is
**discovery of newly labeled work**: if the `issues` webhook that adds an InputLabel drops, `start()`
will not see the issue from the dirty path. This is the highest-frequency external event on the
weakest delivery guarantee, so it is backstopped by the **hourly `ResyncLists`** that re-lists the
watched labels (see *Cold-start sync and periodic resync*), bounding worst-case discovery latency to
≤1h. Pending transitions the loop is already polling are healed sooner by loop-driven reconciles.

Invalidation detail: a key present in `dirty_queue` means "the Reconciler will refresh this within a
debounce window." When the forge supports conditional requests (GitHub: `If-None-Match` + ETag), the
Reconciler's GET sends it and a 304 just promotes `fetched_at` without re-decoding the body —
`forge_etags` is the per-resource last-refresh + ETag ledger.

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

## Cold-start sync and periodic resync

The list-level refresh is one reusable core, `Mirror.ResyncLists(ctx, t tracker.Tracker,
allowlistLabels []string)`, run from two triggers: once at daemon start (`ColdSync`) and on an hourly
ticker thereafter (the lost-hint backstop — see below). It:

1. `ListIssuesByLabel` for each label the loop cares about (input + output labels from
   `config.Loop.Prompts`, plus `SupervisorLabel`, plus the plan-PR label) and `UpsertIssue` for
   each.
2. `ListPRsByLabel(PlanPRLabel)` + open PRs from the input branch prefix list, `UpsertPR` each.
3. No backfill of comments / label events / workflow runs. Because reads never GET, these cannot
   "load lazily on first read" the way the earlier draft assumed. Instead the **first read of an
   unpopulated comments/label-events/workflow-runs key emits a loop-driven `MarkDirty`** for that key
   and returns empty for the current tick; the Reconciler populates it and the next tick reads it.
   The cold-sync goal stays "any list-by-label query post-restart returns the same issue/PR set as
   before" — per-row history converges over the first reconcile cycle after it is first needed.

   Caveat to validate during implementation: the comment snapshot-diff in
   `internal/loop/snapshot.go` must treat "key not yet populated" as "unknown, skip this tick", not
   as "zero comments" — otherwise a first post-restart read could misclassify existing comments as
   absent. The diff already persists its baseline on the meta dir, so the empty-then-populate tick is
   a no-op as long as it distinguishes unpopulated from empty.

`ColdSync` (the startup trigger) runs `ResyncLists` serially before `Runner.Process` is allowed to
start its first tick. A failure logs and the daemon still starts (issue/PR rows just stay absent
until the first webhook- or loop-driven reconcile, or the next hourly resync, fills them); a hard
fail-closed would tie daemon liveness to a forge availability spike, which the loop is otherwise
designed to tolerate.

**Hourly resync (lost-hint backstop).** Webhooks are at-most-once, and the read path never GETs, so a
dropped `issues`/`pull_request` delivery would otherwise hide a change until the next restart — most
importantly the *discovery* of newly-labeled work (the highest-frequency external event on the
weakest delivery guarantee). The same `ResyncLists` core therefore also runs on an hourly per-loop
ticker, bounding worst-case staleness — including discovery latency — to ≤1h instead of "until next
restart". This is cheap and unconditional-safe to run hourly because:

- It re-runs the **list** queries, so it heals discovery: an issue that entered a watched label set
  while a webhook was dropped reappears in the list and is upserted, even though no row existed to
  refresh. (A per-row staleness sweep could not do this — it has nothing to scan for an unseen
  issue.)
- It funnels its `UpsertX`es through the **same Reconciler inbox** as every other write, so the
  single-writer invariant is untouched — this is the existing write path on a timer, not a second
  writer.
- `UpsertIssue`/`UpsertPR` are idempotent and keep the `incoming.updated_at >= existing.updated_at`
  guard, so re-listing an unchanged repo writes nothing and cannot regress a row — no diffing needed.
- Each list GET sends `If-None-Match` from `forge_etags`; on a quiet repo nearly all return **304**
  (no body decode, and on GitHub a 304 doesn't count against the rate limit). A typical loop is
  ~5–15 conditional GETs/hour, almost all 304s.

The hourly resync rides the existing per-loop cleanup tick in `internal/loop/cleanup` (which already
runs `Mirror.Compact`), so no new goroutine lifecycle is introduced. It carries **per-loop jitter**
(an offset derived from a hash of the loop name) so a multi-loop daemon does not fire every loop's
resync at the top of the hour and stampede the forge. It does **not** touch comments / label events /
workflow runs (those stay lazy via loop-driven `MarkDirty`), and does not affect the GitHub-only
label-event *timing* path used by `resolveMultiLoop` — it refreshes label *membership* only.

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

- **Stale-mirror-causing-wrong-decision** (the issue's stated worst case): handled by the eventual-
  consistency model, not by read-time GETs. The loop's own writes are observable immediately
  (write-through `UpsertX` from the mutation response), and the external transitions a decision waits
  on — `GetPR` mergeability, `GetCIStatus` pending runs — are kept fresh by **loop-driven reconciles**
  (`MarkDirty` each poll iteration), so a label move or merge is at worst delayed by one reconcile
  cycle, never made on corrupt data.
- **Dropped-webhook discovery stall (bounded to ≤1h):** with no read-time refresh, a dropped
  `issues` webhook that adds an InputLabel leaves the issue invisible to `start()` until a resync
  re-lists the label. The **hourly `ResyncLists`** (see *Cold-start sync and periodic resync*) caps
  this at ≤1h rather than "until next restart". Pending transitions the loop already polls are healed
  sooner still by loop-driven reconciles. If even 1h proves too slow on a forge with a poor delivery
  record, the resync interval is a single constant to lower.
- **Schema migration mid-deploy**: the mirror file lives on the persistent volume; a binary that
  requires v2 against a v1 file runs migration on `Open`. A binary that finds v3 against its v2
  expectation refuses to start (operator must roll forward, not back).
- **Cold start back-pressure**: ColdSync paginates with `Per-Page=100` and respects the GitHub
  `Retry-After` header through the forge library's existing retry layer. For a loop with N=10k
  issues this is ~100 API calls; the daemon starts processing immediately after these complete
  (typically <30s for a healthy quota).
- **DB corruption**: any open/migrate/integrity error logs `forgemirror: DB unreadable, falling back
  to passthrough` and `CachedClient` reverts to **direct forge reads** (the plain `tracker.Client`
  path, GETting on every read) so the daemon stays up. This is the one degraded mode that breaks the
  "reads never GET" invariant on purpose — it trades the cache for availability when the mirror is
  unusable. Operator action: delete `forge.db` to force a fresh ColdSync.
- **Disk pressure**: comments + label_events grow unboundedly on a busy repo. A background
  `Mirror.Compact(ctx)` (called from the existing per-loop cleanup tick in `internal/loop/cleanup`)
  deletes comments older than 90 days for issues whose state is `closed`, plus `VACUUM` once per 7
  days.
- **Webhook storm / reconcile backlog**: because a webhook only marks dirty, a flood can't
  write-amplify the DB — coalescing caps work at one GET per resource per debounce window. If GETs
  can't keep up (quota throttle, forge slow), `dirty_queue` simply grows; `dirty_queue_depth`
  exposes it and the per-key exponential backoff bounds retry pressure. No marked update is lost —
  the worst case is staleness bounded by how fast the Reconciler drains, and the loop-driven
  `MarkDirty` on pending CI/mergeability keeps re-enqueueing the keys a decision is actually waiting
  on until they reconcile.

## Telemetry

Add counters to `internal/metrics`:

- `forgemirror_hit_total{kind}` / `forgemirror_miss_total{kind}` — per read method. Since reads never
  GET, a "miss" is "key not yet populated" (returned empty + emitted a loop-driven `MarkDirty`), not
  a forge fetch; a sustained miss rate flags rows that webhooks/ColdSync aren't keeping populated.
- `forgemirror_dirty_marked_total{event,source}` — hints accepted, `source` = `webhook|loop` so the
  operator can see how much freshness is webhook-driven vs. loop-driven (pending CI/mergeability).
- `forgemirror_reconcile_total{kind,result}` — Reconciler GETs; `result` is `ok|not_modified|error`.
- `forgemirror_dirty_queue_depth` — gauge of un-drained `dirty_queue` rows. Together with the
  reconcile error rate, the health signal for the hint→reconcile path: a rising depth means GETs
  aren't keeping up (quota throttle or forge slowness).
- `forgemirror_resync_total{trigger}` — `ResyncLists` runs, `trigger` = `startup|periodic`; a flat
  periodic count with occasional non-304 reconciles is the signal the hourly backstop is doing its
  job without churn.
- `forgemirror_resync_seconds{trigger}` — histogram of `ResyncLists` duration per loop, labelled by
  the same `startup|periodic` trigger.

## Tests

- `mirror_test.go` — open / migrate / round-trip per table, including the `updated_at` monotonic
  guard.
- `reconcile_test.go` — `MarkDirty` enqueues; a burst on one key coalesces to a **single** GET after
  the debounce; a failing GET bumps `attempts` and retries with backoff while leaving the bit set;
  the `dirty_queue` row survives a `Close`/`Open` cycle and is drained on the next `Open` ignoring
  the debounce (crash-safety + startup drain).
- `keys_test.go` (new in `internal/webhook/`) — small fixtures map GitHub/GitLab/Gitea envelopes to
  the expected resource keys; a malformed envelope yields no key and no panic.
- `cached_test.go` (new in `internal/tracker/`) — verifies reads are served purely from the mirror
  with no forge GET (a fake underlying client that fails the test if any read-path GET fires);
  write-through populates the mirror from the mutation response so a read-after-write sees the new
  value with no webhook; an empty mirror returns empty rather than falling through to the forge; and
  the loop-driven `MarkDirty` on pending mergeability/CI enqueues a reconcile.
- `coldsync_test.go` — N=500 issues pages through a fake tracker; asserts no duplicate UPSERTs and
  total wall-time bound. Also covers `ResyncLists` re-run: a second run over an unchanged fake writes
  no new rows (idempotent, `updated_at` guard holds), and a run after a label is added out-of-band
  (simulating a dropped webhook) discovers the issue — proving the hourly backstop heals discovery.
- Existing `internal/loop/*_test.go` continue to pass with `Runner.Tracker` set to a `CachedClient`
  over a fake — already proves end-to-end behaviour is unchanged.

## Rollout

Commits, in order (one per PR-style commit per AGENTS.md):

1. `feat(forgemirror): add package skeleton + sqlite open/migrate (v1 schema)`
2. `feat(forgemirror): issues, prs, comments, label_events, workflow_runs CRUD`
3. `feat(webhook): ResourceKeys identity extraction (GitHub + GitLab/Gitea)`
4. `feat(forgemirror): dirty_queue + Reconciler (GET-on-dirty, debounce, backoff)`
5. `feat(forgemirror): ResyncLists + ColdSync + per-resource ETag/fetched-at ledger`
6. `feat(tracker): CachedClient wrapping forge calls with the mirror`
7. `feat(daemon): wire CachedClient + Reconciler + ColdSync per loop`
8. `feat(loop): hourly ResyncLists backstop on the per-loop cleanup tick (jittered)`
9. `feat(metrics): forgemirror hit/miss/reconcile/resync counters`
10. `feat(forgemirror): Compact() + 90d retention for closed-issue comments`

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
  back to a forge GET once the cache ages past `maxRowAge`?
  A: **Resolved differently — reads never GET.** The read path is pure-mirror with no `maxRowAge`
  refresh-on-read; `ListIssuesByLabel` always returns the mirror's current label snapshot. Freshness
  is the Reconciler's job (webhook- and loop-driven hints) and the lost-hint backstop is startup
  `ColdSync` plus an hourly `ResyncLists` (≤1h worst-case discovery latency). See *Wiring into the
  tick loop*, *Cold-start sync and periodic resync*, and the discovery-stall entry in *Failure modes*.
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
