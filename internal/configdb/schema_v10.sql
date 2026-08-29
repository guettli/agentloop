-- configdb schema v10: per-issue cost cap (issue #976). The cumulative
-- estimated agent spend (in USD) allowed on a single issue across all of its
-- runs before the loop escalates it to a human instead of starting or resuming
-- more agents. A zero-valued column keeps every existing loop on today's
-- behaviour (cap disabled), so upgrading an existing store is a no-op
-- behavioural change.

ALTER TABLE repo ADD COLUMN max_issue_cost_usd REAL NOT NULL DEFAULT 0;
