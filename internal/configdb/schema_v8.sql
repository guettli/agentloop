-- configdb schema v8: operator-configurable clamp for repo-triggered jobs
-- (issue #1213). A ServiceAccount-name override (empty = built-in default) and
-- an optional allowed-registry allowlist. Zero-valued column / zero rows keep
-- existing loops on the built-in defaults, so upgrading is a no-op.

ALTER TABLE repo ADD COLUMN repo_job_service_account TEXT NOT NULL DEFAULT '';

CREATE TABLE repo_job_allowed_registry (
  repo_name TEXT NOT NULL,
  registry  TEXT NOT NULL,
  ordinal   INTEGER NOT NULL,
  PRIMARY KEY (repo_name, ordinal),
  UNIQUE (repo_name, registry),
  FOREIGN KEY (repo_name) REFERENCES repo(name) ON DELETE CASCADE
);
