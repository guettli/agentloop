-- configdb schema v12: per-repo opt-in for the SRE alert receiver (issue
-- #1166). When enabled, POST /alerts/{loop} accepts Alertmanager webhook
-- deliveries for this loop, the traditional summarizer turns each firing alert
-- into an issue labelled loop/sre, and the sre agent root-causes it. A
-- zero-valued column keeps every existing loop on today's behaviour (receiver
-- disabled — the endpoint returns 503), so upgrading an existing store is a
-- no-op behavioural change and an operator turns it on per repo.

ALTER TABLE repo ADD COLUMN sre_alerts_enabled INTEGER NOT NULL DEFAULT 0;
