-- configdb schema v11: fast-fail a worker Pod wedged before the agent starts
-- (issue #746 follow-up). pending_infra_timeout_sec is how long the watchdog
-- waits before failing a Pod stuck in a fatal pre-start state (missing pull
-- secret, bad image, failed init container) instead of leaving it to run out
-- the runtime budget. Existing rows default to 180s (= DefaultPendingInfraTimeout,
-- 3m) so upgrading an existing store turns the fast path ON, matching a fresh
-- install; a per-prompt 0 (set via config) disables it.

ALTER TABLE prompt ADD COLUMN pending_infra_timeout_sec INTEGER NOT NULL DEFAULT 180;
