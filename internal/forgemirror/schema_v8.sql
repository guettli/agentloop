-- forgemirror schema v8: who opened each PR.
--
-- The loop maps an open PR to an issue by its head branch ("issue-<N>-*").
-- Without the author, a stranger's fork PR on a matching branch could become
-- the issue's code PR -- CI gate, review lane, auto-merge -- so the lookup now
-- only accepts PRs whose author is on the loop's allowlist
-- (guettli/agentloop#1596). The mirror needs the login to answer that without
-- a forge round-trip.
--
-- '' means "not known yet": rows written before this column existed, and rows
-- from a source that does not carry the author (the GraphQL status batch). A
-- reader must treat '' as unknown and ask the forge, never as "allowed".
-- UpsertPR keeps a known author when a later write carries none: a PR's author
-- never changes.

ALTER TABLE prs ADD COLUMN author TEXT NOT NULL DEFAULT '';
