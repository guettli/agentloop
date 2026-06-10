-- forgemirror schema v3: a re-mark counter on the dirty queue.
--
-- Closes a lost-invalidation race: if a webhook re-marks a key while the
-- Reconciler is mid-GET of that key, the post-GET clear must NOT delete the
-- row (the GET predates the new change). seq increments on every MarkDirty;
-- the Reconciler captures it at selection and only clears the row if seq is
-- unchanged, so a re-mark during the fetch keeps the key queued for another
-- reconcile.

ALTER TABLE dirty_queue ADD COLUMN seq INTEGER NOT NULL DEFAULT 0;
