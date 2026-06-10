# Plan — Issue #329: Persistent DB mirror of Forge

## Goal

Add a SQLite-backed mirror of the read-only forge state the loop, webhook receiver and Web UI already fetch from GitHub on every tick. The mirror is the new source of truth for read-paths; forge calls become "refresh-on-miss / refresh-on-webhook" instead of "fetch every tick". Mirror lives on the daemon Pod's persistent volume so a restart re-uses cached state.

Out of scope: writes to the forge (label moves, comments, merges) stay direct via `internal/tracker` — the mirror only models read state. Branches, commits, code review threads are out of scope (the issue's section E names exactly five tables).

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
  webhook_apply.go   // Apply(ctx, webhook.Event, rawBody) -> dirty resource keys
  testdata/
  *_test.go
```

Driver: `modernc.org/sqlite` (pure-Go, registered as `sqlite`). Add to `go.mod` as the only new dep.

Mirror file location: `<DataDir>/<loop-name>/forge.db`. One DB per loop, matching today's per-loop `<DataDir>/<loop-name>/issues/NNNN.meta/` partitioning, so a multi-loop daemon never has two loops writing one DB. Open with `?_pragma=journal_mode(wal)&_pragma=foreign_keys(on)&_pragma=busy_timeout(5000)`.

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
```

Migrations are sequential numbered files (`schema_v1.sql`, `schema_v2.sql`, …) embedded via `//go:embed`. `Mirror.Open` reads `meta_schema.version`, runs missing steps in a transaction, commits. A schema version newer than the binary is a fatal error (no downgrades).

## Two-writer consistency

Two paths produce writes: the tick loop (after every forge GET it issues) and the webhook receiver (when it accepts a verified payload). Both go through `Mirror` and serialize on per-row UPSERTs with `updated_at` as a monotonic guard:

- `UpsertIssue`/`UpsertPR` only overwrite when the incoming `updated_at >= existing.updated_at`. Equal timestamps win for the newer `fetched_at` so a fresh full-fetch can correct a stale webhook delta.
- `ReplaceComments(parentKind, parentNum, slice)` runs a `DELETE … WHERE parent_kind=? AND parent_num=?` + bulk insert inside one transaction. Webhook `issue_comment` (single comment created/edited/deleted) is handled by `UpsertComment` / `DeleteComment` on the single row.
- `AppendLabelEvent` is idempotent on the `UNIQUE(issue_num, created_at, name, action)` constraint — replaying a webhook is safe.
- `UpsertWorkflowRun` keys on `(workflow_id, head_sha)` so re-runs supersede earlier attempts in place, matching today's "newest wins per workflow" reduce in `tracker.GetCIStatus`.

All multi-statement updates run in `BEGIN IMMEDIATE` transactions. SQLite's WAL mode keeps readers concurrent with the single writer.

## Wiring into the tick loop

The mirror sits **behind** `tracker.Tracker`, not in front of it. Two changes:

1. Introduce `tracker.CachedClient` (new file `internal/tracker/cached.go`) that wraps a `*tracker.Client` plus a `*forgemirror.Mirror` and implements the same `Tracker` interface. Read methods consult the mirror first; on miss / expired row they call through to the underlying client and `UpsertX` the result. Write methods (`SetLabels`, `CreateComment`, `UpdateIssueBody`, `MergePR`, `CloseIssue`, `ClosePR`, `SetPRLabels`, `EnsureLabel`, `CreatePR`, `CreateIssue`, `UpdatePRBody`) forward to the underlying client and then refresh the affected row in the mirror so the loop's own mutation is observable on the next read.
2. `daemon.go` builds one `CachedClient` per loop and passes it where `tracker.New` is used today.

Freshness rules per read (initial values, tuned via constants in `cached.go`):

| Method | Mirror serve-from-cache condition |
|---|---|
| `GetIssue` | row exists; otherwise refresh |
| `ListIssuesByLabel` | always refresh — list shape is hard to invalidate from webhooks reliably; mirror is only a cache for the per-row reads it implies |
| `GetPR` | row exists AND `mergeability != "unknown"`; otherwise refresh (matches today's "re-poll on unknown" behaviour) |
| `ListIssueComments` | row of (issue,N) snapshot exists and was fetched within last 60s OR an `issue_comment` webhook has arrived since last refresh that invalidated it; otherwise refresh |
| `ListPRComments` | analogous |
| `GetCIStatus` | rows for `head_sha` exist AND any incomplete run has been re-fetched within 30s; otherwise refresh |
| `ListIssueLabelEvents` | row count for issue ≥ 1 AND no `issues:labeled/unlabeled` webhook newer than last refresh; otherwise refresh |
| `FindPRByBranchPrefix` | scan `prs` table — already authoritative when populated by webhooks; fall back to forge list when no row matches |

The "snapshot fetched_at" gate is stored per resource in `forge_etags` (re-used as a generic last-refresh ledger, not just ETags). When the underlying forge supports conditional requests (GitHub: `If-None-Match` + ETag), `CachedClient` sends it; a 304 promotes `fetched_at` without re-decoding the body.

## Wiring into the webhook receiver

`internal/webhook` today only classifies and verifies. New helper `forgemirror.Apply(ctx, m *Mirror, ev webhook.Event, body []byte) ([]ResourceKey, error)` is called by the webhook HTTP handler in `internal/webui/webhook.go` (where the verified payload already exists) **before** the existing "wake the tick loop" signal fires. The set of dirty resource keys it returns is forwarded to the existing SSE broker so the dashboard repaints without waiting for a poll.

Mapping (the closed set, matching `webhook.relevantEvents`):

| Webhook | Mirror action |
|---|---|
| `issues` (any action) | `UpsertIssue` from payload; on `labeled`/`unlabeled` also `AppendLabelEvent` |
| `issue_comment` | `UpsertComment` / `DeleteComment` keyed on the comment id in payload |
| `pull_request` | `UpsertPR`; on `labeled`/`unlabeled` also touch PR labels |
| `check_run`, `check_suite`, `workflow_run` | `UpsertWorkflowRun` keyed on `(workflow_id, head_sha)` |
| `status` | legacy path: do not mirror commit statuses in v1; let `GetCIStatus` re-fetch through the client |
| GitLab `issue`/`merge_request`/`note`/`pipeline` | parsed by separate parsers in `webhook_apply_gitlab.go`; mapped to the same row writes |

Payload parsing is best-effort: a parse failure logs and returns nil so the verified webhook still wakes the loop (failing closed would mean a single schema surprise breaks the whole pipeline). A subsequent forge GET corrects any drift.

## Cold-start sync

`Mirror.ColdSync(ctx, t tracker.Tracker, allowlistLabels []string)` is called once at daemon start per loop. It:

1. `ListIssuesByLabel` for each label the loop cares about (input + output labels from `config.Loop.Prompts`, plus `SupervisorLabel`, plus the plan-PR label) and `UpsertIssue` for each.
2. `ListPRsByLabel(PlanPRLabel)` + open PRs from the input branch prefix list, `UpsertPR` each.
3. No backfill of comments / label events / workflow runs — those load lazily on first read. The cold-sync goal is "any list-by-label query post-restart returns the same set as before"; per-row history can wait for the first read.

ColdSync runs serially before `Runner.Process` is allowed to start its first tick. A failure logs and the daemon still starts (mirror just stays empty and behaves like a passthrough on the first read of each row); a hard fail-closed would tie daemon liveness to a forge availability spike, which the loop is otherwise designed to tolerate.

## Web UI read path

The Web UI currently inspects the on-disk meta dirs and asks `tracker.Tracker` for nothing (it is read-only against the filesystem). The mirror unlocks one new use case: showing forge truth (issue title/body/labels, PR status, comment counts) without an API call.

Phase 2 (separate PR, listed here so the design accommodates it): `internal/webui/data.go` gets an optional `*forgemirror.Mirror` and merges the row data into `IssueView` / per-issue page. The `apiv1` package gets `/api/v1/forge/issues/{n}` and `/api/v1/forge/prs/{n}` endpoints reading directly from the mirror. The SSE broker fans `forgemirror.Apply`'s dirty keys to subscribers as a new `forge` event name.

This PR (#329) only adds the package and wires it behind `CachedClient` and the webhook receiver. The Web UI read-out is a follow-up PR so review surface stays manageable.

## Failure modes & guardrails

- **Stale-mirror-causing-wrong-decision** (the issue's stated worst case): `CachedClient` always re-fetches on the methods the loop uses to make terminal decisions — `GetPR` when mergeability is unknown, `GetCIStatus` when any run is pending, `ListIssueComments` for the snapshot diff in `internal/loop/snapshot.go`. Decisions that lead to label moves or merges never trust a stale row.
- **Schema migration mid-deploy**: the mirror file lives on the persistent volume; a binary that requires v2 against a v1 file runs migration on `Open`. A binary that finds v3 against its v2 expectation refuses to start (operator must roll forward, not back).
- **Cold start back-pressure**: ColdSync paginates with `Per-Page=100` and respects the GitHub `Retry-After` header through the forge library's existing retry layer. For a loop with N=10k issues this is ~100 API calls; the daemon starts processing immediately after these complete (typically <30s for a healthy quota).
- **DB corruption**: any open/migrate/integrity error logs `forgemirror: DB unreadable, falling back to passthrough` and `CachedClient` swaps in a no-op mirror so the daemon stays up. Operator action: delete `forge.db` to force a fresh ColdSync.
- **Disk pressure**: comments + label_events grow unboundedly on a busy repo. A background `Mirror.Compact(ctx)` (called from the existing per-loop cleanup tick in `internal/loop/cleanup`) deletes comments older than 90 days for issues whose state is `closed`, plus `VACUUM` once per 7 days.

## Telemetry

Add counters to `internal/metrics`:

- `forgemirror_hit_total{kind}` / `forgemirror_miss_total{kind}` — per read method, lets the operator see the cache hit rate.
- `forgemirror_apply_total{event,result}` — webhook ingest stats; `result` is `ok|parse_error|skip`.
- `forgemirror_resync_seconds` — histogram of ColdSync duration per loop.

## Tests

- `mirror_test.go` — open / migrate / round-trip per table, including the `updated_at` monotonic guard.
- `webhook_apply_test.go` — table-driven on golden payloads under `testdata/payloads/` (GitHub + GitLab + Gitea); validates row state after each event.
- `cached_test.go` (new in `internal/tracker/`) — verifies hit-through, miss-then-fetch, and "decision methods always re-fetch" guarantees with a fake tracker.
- `coldsync_test.go` — N=500 issues pages through a fake tracker; asserts no duplicate UPSERTs and total wall-time bound.
- Existing `internal/loop/*_test.go` continue to pass with `Runner.Tracker` set to a `CachedClient` over a fake — already proves end-to-end behaviour is unchanged.

## Rollout

Commits, in order (one per PR-style commit per AGENTS.md):

1. `feat(forgemirror): add package skeleton + sqlite open/migrate (v1 schema)`
2. `feat(forgemirror): issues, prs, comments, label_events, workflow_runs CRUD`
3. `feat(forgemirror): webhook Apply for GitHub events`
4. `feat(forgemirror): webhook Apply for GitLab/Gitea events`
5. `feat(forgemirror): ColdSync + per-resource ETag/fetched-at ledger`
6. `feat(tracker): CachedClient wrapping forge calls with the mirror`
7. `feat(daemon): wire CachedClient + ColdSync per loop`
8. `feat(metrics): forgemirror hit/miss/apply counters`
9. `feat(forgemirror): Compact() + 90d retention for closed-issue comments`

Each commit ships with its own tests so the series can land incrementally. No feature flag — the mirror is non-optional once committed; the failure-mode "fallback to passthrough" provides the safety valve.

## Open questions (for inline review)

- Per-loop DB vs one process-wide DB? Picked per-loop here to match the existing per-loop data dir partitioning; flag if you'd prefer one DB and `loop_name` columns.
- 90-day retention threshold for closed-issue comments — too aggressive? Too lenient?
- Should `ListIssuesByLabel` ever be served from the mirror? Today the plan is "always refresh"; a fast path keyed on a per-label "last full list time" would be cheap to add but risks subtle staleness.
- For GitLab/Gitea: should label-event timestamps come from the existing `tracker.ErrLabelTimingUnsupported` fallback, or should the mirror synthesize them from webhook arrival times? The latter would unlock the `resolveMultiLoop` ordering path on non-GitHub forges.
