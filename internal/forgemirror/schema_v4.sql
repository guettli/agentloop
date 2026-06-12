-- forgemirror schema v4: drop the dead workflow_runs table.
--
-- The CI gate has been mirrored as a reduced verdict in ci_status (v2) since
-- #329; the per-run table from v1 never got a caller (no UpsertWorkflowRun /
-- ReplaceWorkflowRuns / ListWorkflowRuns / CountWorkflowRuns calls anywhere in
-- the binary). Removing it makes the schema match the actually-written-to
-- surface. The workflow_runs_sha index is dropped with the table.

DROP TABLE IF EXISTS workflow_runs;
