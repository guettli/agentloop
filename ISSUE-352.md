## Decision

Drop the `workflow_runs` table and its Go CRUD. They are dead code: nothing inside or outside `internal/forgemirror` ever calls `UpsertWorkflowRun`, `ReplaceWorkflowRuns`, `ListWorkflowRuns`, or `CountWorkflowRuns`. The CI gate is already cached as a reduced verdict in `ci_status` (schema v2), and `tracker.ListWorkflowRuns` is a repo-wide pass-through to the live forge that does not mirror per-run rows. Wiring per-run mirroring would only be justified by an actual WebUI consumer; there is none today, so keeping the writers alive is a foot-gun pretending to be load-bearing.

## Changes

**1. Delete the Go code**
- Delete `internal/forgemirror/workflow_runs.go` (whole file).
- Delete the `WorkflowRunRow` struct and its comment from `internal/forgemirror/rows.go` (lines 60–70).
- Delete `TestWorkflowRuns` from `internal/forgemirror/crud_test.go` (lines 214–241).

**2. Add `internal/forgemirror/schema_v4.sql`** — a one-line migration:
```sql
-- forgemirror schema v4: drop the dead workflow_runs table.
-- The CI verdict has lived in ci_status (v2) since #329; the
-- per-run table never got a caller. Removing it makes the
-- schema match the actually-written-to surface.
DROP TABLE IF EXISTS workflow_runs;
```
SQLite drops the `workflow_runs_sha` index with the table; no extra DDL needed.

**3. Bump migration plumbing in `internal/forgemirror/schema.go`**
- Add `schema_v4.sql` to the `//go:embed` directive (line 16).
- Change `currentSchemaVersion = 3` to `4` (line 23).

**4. Update `internal/forgemirror/schema_test.go`**
- Remove `"workflow_runs"` from the `want` list in `TestExpectedTablesExist` (line 74).
- Add a focused regression test `TestSchemaV4DropsWorkflowRuns`: open a temp DB, assert `workflow_runs` is absent in `sqlite_master`, assert `ci_status` still present, and assert `SchemaVersion() == 4`. This protects against a future re-add by accident.

**5. Leave `schema_v1.sql` untouched.** It is the historical create-from-zero baseline; rewriting v1 would diverge fresh installs from upgraded installs and break the principle that migrations are append-only. Fresh installs will run v1→v2→v3→v4 in one transaction and end up without the table, which is correct.

**6. Docs touch-ups (small)**
- In `ISSUE-329.md`, strike the `workflow_runs.go // UpsertWorkflowRun, ListWorkflowRuns, LatestRunPerWorkflow` line from the file map, and the matching paragraph about `UpsertWorkflowRun` keying on `(workflow_id, head_sha)`. Add a one-sentence "Resolved in #352" note so the audit trail stays honest.
- In `questions.md`, if there is an open item about the per-run table, mark it answered (drop direction).

## Out of scope (deliberately)

- `tracker.ListWorkflowRuns` and `internal/tracker/workflows.go` stay. They are live forge calls used by `internal/loop/loop.go:695` and are unrelated to the mirror's dead table — they read the full repo, not per-head SHA.
- No change to the `ci_status` cache path (`internal/forgemirror/ci.go`, schema v2).
- No WebUI work; reopen this question only when a UI surface actually needs the per-run breakdown, at which point the right shape is likely a new table designed for that view rather than the old one.

## Validation

- `go test ./internal/forgemirror/...` — schema tests, migration idempotency, and CI mirror tests pass.
- `go test ./...` — full suite, since nothing else should depend on the removed symbols.
- `go vet ./...` and `go build ./...` to catch any stale imports of `WorkflowRunRow`.
- Manually open an existing mirror DB created at v3 and confirm it migrates to v4 and the table is gone; open a fresh DB and confirm it starts at v4 without the table. (Both can be covered by the new test in step 4.)

## Risk

Negligible. The migration is a single `DROP TABLE` with no readers; the no-downgrade guard in `migrate()` already prevents an older binary from running against a v4 file, so we will not see a v3 binary look for a missing table.
