-- forgemirror schema v6: one database for all repos.
--
-- Every table gains a `loop` column and every key becomes composite on it, so
-- a single file holds every loop's mirror and a cross-loop read is one indexed
-- statement instead of N opens.
--
-- WHY, concretely: the dashboard reads are cross-loop (the "waiting for you"
-- sections and the recent-issues strip walk every loop), and they were the
-- expensive half of the daemon's event sweep. With a file per loop they can
-- never be one statement -- and not merely for tidiness: SQLite caps ATTACH at
-- 10 databases, measured on the modernc driver in use here, while production
-- already runs 11 loops. So the per-file layout had no path to a single
-- cross-loop query at all (guettli/agentloop#1452).
--
-- Applied as a normal step in the linear chain, so a fresh file passes through
-- the v1..v5 per-loop shape on its way here. That costs ~1.5 ms once and keeps
-- the migration history readable, which is worth more than skipping it.
--
-- The INSERT...SELECT in each rebuild carries existing rows over with loop=''.
-- In practice it moves nothing: the only database this chain is ever applied to
-- is the new global file, which is empty at this point. Per-loop files are read
-- by the one-time importer with plain SELECTs and are never migrated, so they
-- keep working untouched if this release is rolled back. The '' default exists
-- so the step is still well-defined rather than silently lossy.
--
-- Index order puts `loop` first throughout: every per-loop read filters on it,
-- and a cross-loop read scans the whole index either way.

CREATE TABLE issues_new (
  loop         TEXT NOT NULL,
  number       INTEGER NOT NULL,
  title        TEXT NOT NULL,
  body         TEXT NOT NULL,
  body_preview TEXT NOT NULL DEFAULT '',
  state        TEXT NOT NULL,
  author       TEXT NOT NULL,
  html_url     TEXT NOT NULL,
  labels_json  TEXT NOT NULL,
  updated_at   TEXT NOT NULL,
  fetched_at   TEXT NOT NULL,
  etag         TEXT,
  PRIMARY KEY (loop, number)
);
INSERT INTO issues_new (loop, number, title, body, body_preview, state, author, html_url, labels_json, updated_at, fetched_at, etag)
  SELECT '', number, title, body, body_preview, state, author, html_url, labels_json, updated_at, fetched_at, etag FROM issues;
DROP TABLE issues;
ALTER TABLE issues_new RENAME TO issues;
CREATE INDEX issues_state   ON issues(loop, state);
CREATE INDEX issues_updated ON issues(loop, updated_at);

CREATE TABLE prs_new (
  loop         TEXT NOT NULL,
  number       INTEGER NOT NULL,
  state        TEXT NOT NULL,
  merged       INTEGER NOT NULL,
  mergeability TEXT NOT NULL,
  head_branch  TEXT NOT NULL,
  head_sha     TEXT NOT NULL,
  base_branch  TEXT NOT NULL,
  html_url     TEXT NOT NULL,
  labels_json  TEXT NOT NULL,
  updated_at   TEXT NOT NULL,
  fetched_at   TEXT NOT NULL,
  etag         TEXT,
  PRIMARY KEY (loop, number)
);
INSERT INTO prs_new (loop, number, state, merged, mergeability, head_branch, head_sha, base_branch, html_url, labels_json, updated_at, fetched_at, etag)
  SELECT '', number, state, merged, mergeability, head_branch, head_sha, base_branch, html_url, labels_json, updated_at, fetched_at, etag FROM prs;
DROP TABLE prs;
ALTER TABLE prs_new RENAME TO prs;
CREATE INDEX prs_head_branch ON prs(loop, head_branch);
CREATE INDEX prs_state       ON prs(loop, state);

CREATE TABLE comments_new (
  loop         TEXT NOT NULL,
  id           INTEGER NOT NULL,      -- forge comment id, stable per repo only
  parent_kind  TEXT NOT NULL,
  parent_num   INTEGER NOT NULL,
  author       TEXT NOT NULL,
  body         TEXT NOT NULL,
  created_at   TEXT NOT NULL,
  updated_at   TEXT NOT NULL,
  fetched_at   TEXT NOT NULL,
  PRIMARY KEY (loop, id)
);
INSERT INTO comments_new (loop, id, parent_kind, parent_num, author, body, created_at, updated_at, fetched_at)
  SELECT '', id, parent_kind, parent_num, author, body, created_at, updated_at, fetched_at FROM comments;
DROP TABLE comments;
ALTER TABLE comments_new RENAME TO comments;
CREATE INDEX comments_parent ON comments(loop, parent_kind, parent_num, created_at);

-- label_events keeps a surrogate PK (inserts stay cheap); `loop` joins the
-- natural key so the same issue number in two repos cannot collide.
CREATE TABLE label_events_new (
  rowid_       INTEGER PRIMARY KEY AUTOINCREMENT,
  loop         TEXT NOT NULL,
  issue_num    INTEGER NOT NULL,
  name         TEXT NOT NULL,
  action       TEXT NOT NULL,
  created_at   TEXT NOT NULL,
  UNIQUE(loop, issue_num, created_at, name, action)
);
INSERT INTO label_events_new (loop, issue_num, name, action, created_at)
  SELECT '', issue_num, name, action, created_at FROM label_events;
DROP TABLE label_events;
ALTER TABLE label_events_new RENAME TO label_events;
CREATE INDEX label_events_issue ON label_events(loop, issue_num, created_at);

CREATE TABLE ci_status_new (
  loop       TEXT NOT NULL,
  sha        TEXT NOT NULL,
  branch     TEXT NOT NULL,
  status     TEXT NOT NULL,
  fetched_at TEXT NOT NULL,
  PRIMARY KEY (loop, sha)
);
INSERT INTO ci_status_new (loop, sha, branch, status, fetched_at)
  SELECT '', sha, branch, status, fetched_at FROM ci_status;
DROP TABLE ci_status;
ALTER TABLE ci_status_new RENAME TO ci_status;

CREATE TABLE forge_etags_new (
  loop         TEXT NOT NULL,
  resource_key TEXT NOT NULL,
  etag         TEXT NOT NULL,
  fetched_at   TEXT NOT NULL,
  PRIMARY KEY (loop, resource_key)
);
INSERT INTO forge_etags_new (loop, resource_key, etag, fetched_at)
  SELECT '', resource_key, etag, fetched_at FROM forge_etags;
DROP TABLE forge_etags;
ALTER TABLE forge_etags_new RENAME TO forge_etags;

CREATE TABLE dirty_queue_new (
  loop         TEXT NOT NULL,
  resource_key TEXT NOT NULL,
  dirty_at     TEXT NOT NULL,
  attempts     INTEGER NOT NULL DEFAULT 0,
  last_error   TEXT,
  seq          INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (loop, resource_key)
);
INSERT INTO dirty_queue_new (loop, resource_key, dirty_at, attempts, last_error, seq)
  SELECT '', resource_key, dirty_at, attempts, last_error, seq FROM dirty_queue;
DROP TABLE dirty_queue;
ALTER TABLE dirty_queue_new RENAME TO dirty_queue;
-- (loop, dirty_at), not just dirty_at: dueKeys filters on loop then orders by
-- dirty_at, so a dirty_at-only index is unusable for it and SQLite falls back
-- to the autoindex plus a temp B-tree for the ORDER BY. Measured 1.6x on a
-- realistic queue and 1.7x on a large one, on the hottest query in the package
-- (the reconciler Tick is 100ms x 11 loops, all on the shared connection).
CREATE INDEX dirty_queue_due ON dirty_queue(loop, dirty_at);
