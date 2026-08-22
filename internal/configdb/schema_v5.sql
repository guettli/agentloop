-- configdb schema v5: persist Prompt.ParkingLabels (issue #1128). A prompt may
-- now only route to a plain (non-loop/*) parking target that it declares in
-- parkingLabels, so a typo in the destructive `close` route cannot silently
-- create a junk label and park an issue instead of closing it. The column was
-- missing, so a DB-backed prompt lost its parkingLabels on the round-trip and
-- failed the stricter Prompt.Validate on the next LoadOne.
--
-- The backfill derives the allowlist for existing rows the same way the
-- validator defines it: every route target that is neither a loop/* state
-- label nor a reserved sentinel (NeedSupervisor / close) is a parking target.
-- This keeps a store seeded before this change (e.g. the #1116 triage prompt's
-- `backlog: later` route) loadable after the upgrade instead of tripping
-- validation before the startup re-seed can write the declaration back.

CREATE TABLE prompt_parking_label (
  -- One row per entry in Prompt.ParkingLabels. ordinal preserves list order so
  -- a round-trip Upsert -> LoadOne is stable.
  repo_name   TEXT NOT NULL,
  prompt_name TEXT NOT NULL,
  label       TEXT NOT NULL,
  ordinal     INTEGER NOT NULL,
  PRIMARY KEY (repo_name, prompt_name, ordinal),
  UNIQUE (repo_name, prompt_name, label),
  FOREIGN KEY (repo_name, prompt_name) REFERENCES prompt(repo_name, name) ON DELETE CASCADE
);

INSERT INTO prompt_parking_label (repo_name, prompt_name, label, ordinal)
SELECT repo_name, prompt_name, target,
       ROW_NUMBER() OVER (PARTITION BY repo_name, prompt_name ORDER BY target) - 1
  FROM (
    SELECT DISTINCT repo_name, prompt_name, target
      FROM prompt_route
     WHERE target NOT LIKE 'loop/%'
       AND target NOT IN ('NeedSupervisor', 'close')
  );
