-- forgemirror schema v2: cache the combined CI verdict per head SHA.
--
-- GetCIStatus folds workflow runs AND legacy commit statuses into one verdict;
-- storing the individual sources would need two tables and re-implementing the
-- reduction, so the mirror caches the reduced verdict keyed by the head SHA the
-- caller already passes. Terminal verdicts (success|failure) are served from
-- here within a short TTL; a pending verdict is always re-fetched live.

CREATE TABLE ci_status (
  sha        TEXT PRIMARY KEY,
  branch     TEXT NOT NULL,
  status     TEXT NOT NULL,   -- "success" | "failure" | "pending"
  fetched_at TEXT NOT NULL
);
