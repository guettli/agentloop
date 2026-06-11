## Goal

Stop serializing reads behind in-flight writer transactions on the forgemirror SQLite DB. Today `internal/forgemirror/mirror.go:52` caps the pool at one connection, so WAL's reader concurrency is unreachable; while the Reconciler holds `ReplaceComments` / `AppendLabelEvents` / `ReplaceWorkflowRuns` / `migrate` open, every `GetIssue` / `GetPR` / `IsDirty` / `dueKeys` blocks. The fix is one writer handle plus a separate read-only handle over the same WAL file. This is an optimization, not a correctness bug — behavior must stay identical, including the single-writer invariant.

## Design

Two `*sql.DB` instances inside `Mirror`, both pointing at the same file on disk:

- **`writer`** — `MaxOpenConns=1`. Owns every method that mutates state (see exhaustive list below). Pragmas as today: `journal_mode(wal)`, `foreign_keys(on)`, `busy_timeout(5000)`.
- **`reader`** — `MaxOpenConns=N` (start with `N=4`, configurable later if needed). Opened with the additional pragma `_pragma=query_only(true)` so the connection rejects any accidental write. Same `journal_mode(wal)` / `busy_timeout(5000)` / `foreign_keys(on)`. We do **not** create the file via the reader — it is opened after the writer has finished `migrate(db)` so the schema and `meta_schema` row are already present.

Why both handles, not just `MaxOpenConns>1` on a single pool: with one pool, `database/sql` can hand a writer-bound checkout to a read query and vice versa, and any txn that starts on a connection pins reads on that same connection. Splitting the pool is the simplest way to guarantee a writer txn never blocks a reader checkout.

WAL behavior under `modernc.org/sqlite` + a local-path PVC: WAL is a file-level mode, not a per-connection setting, so the second handle inherits it once the writer has set it. The PVC is a normal POSIX filesystem (no NFS), so WAL's `mmap`/shared-memory requirements are satisfied. We'll add a startup assertion: right after opening, the writer runs `PRAGMA journal_mode` and the reader runs `PRAGMA journal_mode` + `PRAGMA query_only`, and we fail `Open` if either is not `wal` / not `1`.

## Routing: which handle each method uses

Routing follows W/R as mapped:

- **Writer** (all methods that issue `INSERT`/`UPDATE`/`DELETE`/`UPSERT`/`VACUUM` or `BEGIN`):
  `UpsertIssue`, `UpsertPR`, `UpsertWorkflowRun`, `ReplaceWorkflowRuns`, `ReplaceComments`, `AppendLabelEvents`, `SetCIStatus`, `SetETag`, `TouchFetchedAt`, `MarkDirty`, `clearDirty`, `failDirty`, `SetIssueLabels`, `SetIssueBody`, `SetIssueState`, `SetPRLabels`, `SetPRState`, `Compact`, `ResyncLists` (which loops upserts), `migrate` (during `Open`).
- **Reader**:
  `GetIssue`, `GetPR`, `ListIssuesByLabel`, `ListPRsByLabel`, `FindPRByBranchPrefix`, `ListIssueComments`, `ListPRComments`, `listComments`, `CommentCount`, `ListIssueLabelEvents`, `CountLabelEvents`, `ListWorkflowRuns`, `CountWorkflowRuns`, `FreshCIStatus`, `PRNumberByHeadSHA`, `PRNumberByBranch`, `ResolvePR`, `GetETag`, `dueKeys`, `DirtyDepth`, `IsDirty`, `SchemaVersion` / `storedVersion`.

`CachedClient` continues to hold the same `*Mirror` — the routing is internal to each method.

## Implementation steps

1. **Extend `Mirror` to hold both handles.**
   - `internal/forgemirror/mirror.go`: replace the single `db *sql.DB` with `writer *sql.DB` and `reader *sql.DB`. Keep `now`, `metrics`, `lastVacuum` as-is.
   - In `Open`:
     - Open `writer` with current pragma string, `SetMaxOpenConns(1)`, `Ping`, then `migrate(writer)` as today.
     - After successful migration, open `reader` with `openPragmas + "&_pragma=query_only(true)"`, set `SetMaxOpenConns(4)`, `SetMaxIdleConns(4)`, `Ping`.
     - Verify pragmas via a small helper `assertPragmas(db, expectJournal string, expectQueryOnly bool) error` — run `PRAGMA journal_mode` and `PRAGMA query_only` on each handle. Bail with a descriptive error if WAL is unavailable on this filesystem (so the operator finds out at startup, not at first contention).
     - On any failure during reader setup, close the writer before returning the error.
   - `Close`: close both, return joined errors (`errors.Join`).
   - Update the package-level comment on `Mirror` (mirror.go:30-33) and on `openPragmas` (mirror.go:24-27) to reflect reality: "Writer is a single-connection pool; a separate read-only pool serves concurrent reads against the same WAL file. WAL keeps the reader pool lock-free against in-flight writer transactions."

2. **Add accessors and route every method.**
   - Introduce two unexported helpers on `Mirror`:
     ```go
     func (m *Mirror) w() *sql.DB { return m.writer }
     func (m *Mirror) r() *sql.DB { return m.reader }
     ```
     so call sites read naturally (`m.r().QueryRowContext(...)`, `m.w().ExecContext(...)`).
   - Mechanical replacement of `m.db` across the package:
     - `issues.go`: `UpsertIssue` → `m.w()`; `GetIssue`, `ListIssuesByLabel` → `m.r()`.
     - `prs.go`: `UpsertPR` → `m.w()`; `GetPR`, `ListPRsByLabel`, `FindPRByBranchPrefix` → `m.r()`.
     - `comments.go`: `ReplaceComments` (Begin on writer) → `m.w()`; `listComments`, `CommentCount` → `m.r()`.
     - `label_events.go`: `AppendLabelEvents` (Begin on writer) → `m.w()`; `ListIssueLabelEvents`, `CountLabelEvents` → `m.r()`.
     - `workflow_runs.go`: `UpsertWorkflowRun`, `ReplaceWorkflowRuns` → `m.w()`; `ListWorkflowRuns`, `CountWorkflowRuns` → `m.r()`.
     - `ci.go`: `SetCIStatus` → `m.w()`; `FreshCIStatus` → `m.r()`.
     - `etag.go`: `SetETag`, `TouchFetchedAt` → `m.w()`; `GetETag` → `m.r()`.
     - `dirty.go`: `MarkDirty`, `clearDirty`, `failDirty` → `m.w()`; `dueKeys`, `DirtyDepth`, `IsDirty` → `m.r()`.
     - `writethrough.go`: all `SetIssue*` / `SetPR*` → `m.w()`.
     - `compact.go`: `Compact` (DELETE + VACUUM) → `m.w()`. VACUUM still runs on the writer where it is allowed; it remains gated by `lastVacuum` (7-day interval), and under WAL it does not block readers on the reader pool.
     - `resolve.go`: `PRNumberByHeadSHA`, `PRNumberByBranch`, `ResolvePR` → `m.r()`.
     - `sync.go`: `ResyncLists`/`upsertPRs` call `UpsertIssue`/`UpsertPR`, which route themselves; nothing to change here.
     - `schema.go`: `migrate(db)` keeps its parameter (called on writer during `Open`); `storedVersion(db)` is called from both contexts (during `migrate` on writer, from `SchemaVersion()` on reader) — make `SchemaVersion()` use `m.r()`.

3. **Read-only invariant guard.**
   - Add a test that opens a `Mirror`, then runs `INSERT INTO issues …` directly through `m.r()` and asserts the driver returns an error (the `query_only` pragma should trip it). This protects against future refactors silently routing a write to the reader pool.

4. **Concurrency regression test.**
   - New `mirror_concurrency_test.go` in `internal/forgemirror`:
     - Open a `Mirror`, seed an issue.
     - In one goroutine, `BEGIN` on the writer by calling `ReplaceComments` with a moderately large batch of, say, 2 000 rows; in parallel, spin a tight loop on `GetIssue(n)` in a second goroutine.
     - Assert reads complete in < 50 ms each (with generous slack) while the writer transaction is in flight. Without the split, this test will time out / serialize; with the split, it passes.
     - Use `testing.Short()` to skip in `-short` runs so it doesn't bloat CI's fast path.

5. **`CachedClient` audit.**
   - Confirm `CachedClient` still calls only the public `Mirror` surface — it does, today. No change there, but I'll skim `internal/forgemirror/cached*.go` during the change to make sure no caller stashed `m.db` anywhere (a quick grep for `\.db\b` inside the package after the refactor will catch leftovers).

6. **Metrics (optional, parking lot).**
   - Not in scope here, but worth a follow-up: emit `forgemirror_reader_inflight` / `forgemirror_writer_inflight` gauges so we can confirm in prod that the reader pool is doing real work. Mention in PR description, don't ship in this change.

## Verification

- `go test ./internal/forgemirror/...` — existing tests must keep passing unchanged.
- The new `mirror_concurrency_test.go` proves a long-running writer txn does not block reads.
- The new "reader rejects writes" test proves the `query_only` guard is live.
- Manual smoke: run the daemon against a real loop, observe via `sqlite3 forge.db 'pragma journal_mode'` returns `wal`, and check `lsof` shows two distinct fd's for the same file from the daemon.

## Out of scope

- Switching from `database/sql` `Begin()` to `BeginTx` with explicit isolation — default deferred is correct under WAL.
- Splitting Compact's DELETE off the writer or moving VACUUM elsewhere.
- Bumping the writer connection count above 1 (`SetMaxOpenConns(1)` stays; the whole point is to preserve the single-writer model).
- Replacing the SQLite driver. Behavior of `modernc.org/sqlite` + WAL on the local-path PVC is verified via the startup pragma assertions plus the concurrency test, not by swapping drivers.
