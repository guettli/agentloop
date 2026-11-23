-- run_file: the durable copy of a run's RunStore files (agentloop#1516 C2).
-- One file is the rows of (dir, name) in seq order; chunk 0 always exists, so
-- an empty file is one empty row. dir is relative to the leader's data dir.
-- Values above ~2 KiB are TOAST-compressed (pglz by default), which is why
-- streams are stored in chunks of up to 256 KiB rather than per write.
CREATE TABLE run_file (
    dir  text    NOT NULL,
    name text    NOT NULL,
    seq  integer NOT NULL,
    data bytea   NOT NULL,
    PRIMARY KEY (dir, name, seq)
);

-- rundb_state: small markers, e.g. that the one-time backfill of the files
-- that predate this table has finished.
CREATE TABLE rundb_state (
    key   text PRIMARY KEY,
    value text NOT NULL
);
