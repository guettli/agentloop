-- forgemirror schema v7: the index the PR lookups needed, and one that was
-- only half-usable.
--
-- Both found by reading EXPLAIN QUERY PLAN against the live production mirror
-- (1,671 issues / 1,629 PRs / 5,327 comments / 24,512 label events).
--
-- 1. prs(loop, head_sha) did not exist. PRNumberByHeadSHA filters on
--    loop AND head_sha, so without it SQLite could only seek on the loop
--    prefix of the primary key and then scan every PR in that loop -- 597 rows
--    for the agentloop loop. It backs the webhook CI resolver, which turns a
--    check_run event into "which PR is this?".
--
--    Honest about the size of this: these run per webhook event, not on a hot
--    loop, and the rows are few enough that the scan was microseconds. The
--    plan is strictly better and the index costs one b-tree on a table that
--    sees a few writes a minute; it is not a measured speedup, because at this
--    row count I could not measure one reliably.
--
-- 2. comments_parent ended at created_at while listComments orders by
--    (created_at, id), so SQLite satisfied the seek from the index and then
--    built a temp b-tree for the id tiebreak. Extending the index to id
--    removes the sort entirely ("USE TEMP B-TREE FOR RIGHT PART OF ORDER BY"
--    disappears from the plan).
--
-- Note what is NOT here: issues(loop, state) and prs(loop, state) already
-- exist and are correctly NOT chosen for the open-only list reads, because
-- those order by number and the primary key already provides that order --
-- using the state index would trade a scan for a sort. That is the planner
-- being right, not a missing index.

CREATE INDEX IF NOT EXISTS prs_head_sha ON prs(loop, head_sha);

-- IF EXISTS, not bare DROP. A bare drop against a file whose index is
-- already absent fails the whole migration, and OpenStore turns that into
-- passthrough for EVERY loop: all reads go live to the forge, the rate limit
-- becomes binding, and mirrored titles/labels/state vanish from the UI. v6
-- always creates it, so this should be unreachable -- which is exactly the
-- kind of assumption that is worth one keyword.
DROP INDEX IF EXISTS comments_parent;
CREATE INDEX IF NOT EXISTS comments_parent ON comments(loop, parent_kind, parent_num, created_at, id);
