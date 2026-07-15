-- configdb schema v3: persist the config.Chat block (issue #851). Zero-valued
-- columns preserve today's behaviour (chat disabled), so an upgrade of an
-- existing store is a no-op behavioural change.

ALTER TABLE repo ADD COLUMN chat_enabled        INTEGER NOT NULL DEFAULT 0; -- 0/1
ALTER TABLE repo ADD COLUMN chat_question_route TEXT NOT NULL DEFAULT '';
ALTER TABLE repo ADD COLUMN chat_retention_sec  INTEGER NOT NULL DEFAULT 0;
