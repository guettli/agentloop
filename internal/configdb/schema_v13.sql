-- configdb schema v13: per-repo preflight capability probes (issue: agent runs
-- blind when its validation toolchain is missing). Each command must exit 0 in
-- a freshly-cloned worker before the agent starts; a non-zero exit fails the
-- worker preflight loudly (worker_preflight_failed) and escalates without
-- burning the code/CI-fix budget, instead of the agent guessing fixes it cannot
-- validate and exhausting its retries one slow CI round-trip at a time.
--
-- Zero rows keep every existing loop on today's behaviour (no project probes,
-- only the built-in basic-tool checks), so upgrading an existing store is a
-- no-op and an operator opts a repo in.

CREATE TABLE repo_preflight_command (
  repo_name TEXT NOT NULL,
  command   TEXT NOT NULL,
  ordinal   INTEGER NOT NULL,
  PRIMARY KEY (repo_name, ordinal),
  FOREIGN KEY (repo_name) REFERENCES repo(name) ON DELETE CASCADE
);
