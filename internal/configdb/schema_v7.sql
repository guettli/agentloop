-- configdb schema v7: repo-triggered jobs (issue #1209). An opt-in flag plus
-- the operator's per-config approval pins. Zero-valued column / zero rows keep
-- every existing loop on today's behaviour (feature off), so upgrading an
-- existing store is a no-op behavioural change.

ALTER TABLE repo ADD COLUMN repo_triggered_jobs INTEGER NOT NULL DEFAULT 0; -- 0/1

-- The operator's pin list: a repo-committed job config runs only at a content
-- hash listed here. One row per (loop, job name); FK-cascaded like every other
-- side table so DeleteRepo clears it in a single DELETE FROM repo.
CREATE TABLE repo_job_fingerprint (
  repo_name    TEXT NOT NULL,
  job_name     TEXT NOT NULL,
  content_hash TEXT NOT NULL,
  PRIMARY KEY (repo_name, job_name),
  FOREIGN KEY (repo_name) REFERENCES repo(name) ON DELETE CASCADE
);
