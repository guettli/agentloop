-- configdb schema v1: the on-disk shape of the v2 "config in the DB" store.
-- Applied inside a single transaction by migrate(); PRAGMA user_version /
-- schema_migration.version are written by the migrator, not here.
--
-- Every column maps 1:1 to a field on internal/config.Config or
-- internal/config.Prompt. Durations are stored as integer seconds so the
-- values remain human-readable in the sqlite3 shell without a codec.
-- Foreign keys use ON DELETE CASCADE so DeleteRepo can nuke a repo with a
-- single DELETE FROM repo instead of a manual multi-table wipe.

CREATE TABLE schema_migration (
  version INTEGER NOT NULL PRIMARY KEY
);

CREATE TABLE repo (
  -- name is the repo name (directory name in the file-based world) and is the
  -- store's addressing key.
  name                   TEXT PRIMARY KEY,
  dir                    TEXT NOT NULL,

  -- Fields from internal/config.Config, flattened.
  repo_url               TEXT NOT NULL,
  bot_username           TEXT NOT NULL DEFAULT '',
  head_branch            TEXT NOT NULL DEFAULT '',
  rate_limit_window_sec  INTEGER NOT NULL DEFAULT 0,
  rate_limit_max         INTEGER NOT NULL DEFAULT 0,
  default_prompts        INTEGER NOT NULL DEFAULT 1, -- 0/1
  idle_alert_window_sec  INTEGER NOT NULL DEFAULT 0,
  stuck_alert_window_sec INTEGER NOT NULL DEFAULT 0,
  -- Per-repo webhook secret OVERRIDE. Empty is the NORMAL, healthy case, not
  -- "webhooks disabled": when empty the daemon signs (auto-install) and verifies
  -- deliveries with the daemon-wide AGENTLOOP_WEBHOOK_SECRET instead (see
  -- internal/webui.handleWebhook and mirrors.go ensureWebhookInstalled). Populate it
  -- only to give one repo a secret different from the shared one. Do NOT infer
  -- "this repo has no webhook" from an empty value here -- the authoritative
  -- wired state is mirrorRegistry.webhookStatusFor. See KUBERNETES.md "Webhooks".
  webhook_secret         TEXT NOT NULL DEFAULT '',
  worker_image           TEXT NOT NULL DEFAULT '',
  devcontainer           INTEGER NOT NULL DEFAULT 0  -- 0/1
);

CREATE TABLE repo_username (
  -- The Config.Usernames and Config.BotUsernames allowlists share this table:
  -- is_bot=0 rows rehydrate Usernames, is_bot=1 rows rehydrate BotUsernames.
  -- ordinal preserves list order so a round-trip Upsert -> LoadOne is stable.
  repo_name TEXT NOT NULL,
  username  TEXT NOT NULL,
  is_bot    INTEGER NOT NULL DEFAULT 0,
  ordinal   INTEGER NOT NULL,
  PRIMARY KEY (repo_name, is_bot, ordinal),
  UNIQUE (repo_name, is_bot, username),
  FOREIGN KEY (repo_name) REFERENCES repo(name) ON DELETE CASCADE
);

CREATE TABLE repo_exclusion_label (
  repo_name TEXT NOT NULL,
  label     TEXT NOT NULL,
  ordinal   INTEGER NOT NULL,
  PRIMARY KEY (repo_name, ordinal),
  UNIQUE (repo_name, label),
  FOREIGN KEY (repo_name) REFERENCES repo(name) ON DELETE CASCADE
);

CREATE TABLE repo_supervisor_notify_url (
  repo_name TEXT NOT NULL,
  url       TEXT NOT NULL,
  ordinal   INTEGER NOT NULL,
  PRIMARY KEY (repo_name, ordinal),
  FOREIGN KEY (repo_name) REFERENCES repo(name) ON DELETE CASCADE
);

CREATE TABLE prompt (
  -- (repo_name, name) is the natural key; name matches Prompt.Name (the
  -- filename without .md in the file-based world).
  repo_name                      TEXT NOT NULL,
  name                           TEXT NOT NULL,
  path                           TEXT NOT NULL DEFAULT '',

  -- Fields from internal/config.Prompt, flattened. Durations in seconds.
  input_label                    TEXT NOT NULL,
  in_process_label               TEXT NOT NULL,
  output_label                   TEXT NOT NULL,
  open_only                      INTEGER NOT NULL DEFAULT 1, -- 0/1
  concurrency                    INTEGER NOT NULL,
  timeout_sec                    INTEGER NOT NULL,
  max_restarts                   INTEGER NOT NULL,
  max_infra_retries              INTEGER NOT NULL,
  max_timeouts                   INTEGER NOT NULL,
  ci_gate_label                  TEXT NOT NULL DEFAULT '',
  max_ci_fixes                   INTEGER NOT NULL,
  ci_pending_timeout_sec         INTEGER NOT NULL,
  max_issue_updates              INTEGER NOT NULL,
  max_pr_feedback                INTEGER NOT NULL,
  ci_pass_label                  TEXT NOT NULL DEFAULT '',
  auto_merge_label               TEXT NOT NULL DEFAULT '',
  waiting_for_review_label       TEXT NOT NULL DEFAULT '',
  merge_method                   TEXT NOT NULL DEFAULT '',
  max_conflict_fixes             INTEGER NOT NULL,
  merge_fix_concurrency          INTEGER NOT NULL,
  max_unknown_mergeability_polls INTEGER NOT NULL,
  update_issue_body              INTEGER NOT NULL DEFAULT 0, -- 0/1

  -- builtin mirrors Repo.Builtin[name]: 1 means the prompt body was seeded
  -- from the embedded defaults, 0 means it came from a user file. Stored on
  -- the prompt itself so LoadOne can rebuild the Repo.Builtin map without a
  -- separate table.
  builtin                        INTEGER NOT NULL DEFAULT 0, -- 0/1

  -- body is the markdown prompt text (front-matter stripped).
  body                           TEXT NOT NULL,

  PRIMARY KEY (repo_name, name),
  FOREIGN KEY (repo_name) REFERENCES repo(name) ON DELETE CASCADE
);

CREATE TABLE prompt_route (
  -- One row per (prompt, token) entry in Prompt.Routes.
  repo_name   TEXT NOT NULL,
  prompt_name TEXT NOT NULL,
  token       TEXT NOT NULL,
  target      TEXT NOT NULL,
  PRIMARY KEY (repo_name, prompt_name, token),
  FOREIGN KEY (repo_name, prompt_name) REFERENCES prompt(repo_name, name) ON DELETE CASCADE
);
