-- configdb schema v9: opt-in wrong-repo routing (issue #1047). When enabled,
-- agentloop detects an issue that belongs in a different repo ALSO managed by
-- this instance, asks the author to confirm, and transfers it. Zero-valued
-- column keeps existing loops on today's behaviour, so upgrading is a no-op.

ALTER TABLE repo ADD COLUMN repo_routing INTEGER NOT NULL DEFAULT 0;
