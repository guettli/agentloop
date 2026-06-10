-- forgemirror schema v1. See ISSUE-329.md "Schema (v1)".
-- Applied inside a single transaction by migrate(); meta_schema.version is
-- written by the migrator, not here.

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
CREATE INDEX issues_state    ON issues(state);
CREATE INDEX issues_updated  ON issues(updated_at);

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
