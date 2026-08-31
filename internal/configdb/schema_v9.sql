-- configdb schema v9: repo-routing lane (issue #1047). An opt-in flag that
-- lets a loop offer to move an issue filed in the wrong repo to the matching
-- one among the instance's configured repos. Zero-valued column keeps every
-- existing loop on today's behaviour (feature off), so upgrading an existing
-- store is a no-op behavioural change.

ALTER TABLE repo ADD COLUMN repo_routing_enabled INTEGER NOT NULL DEFAULT 0; -- 0/1
