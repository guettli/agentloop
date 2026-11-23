-- The durable copy of the run files (agentloop#1516 C2). dir is the run
-- directory relative to the leader's data dir, name the file in it.
--
-- run_file_head names the current copy of each file: its generation. Every
-- new copy (a Put, or a stream opened again by a reconnecting worker) gets a
-- fresh generation from run_file_gen, and readers only follow the head. So a
-- stale writer that still flushes after a newer copy started cannot corrupt
-- it: its chunks carry the old generation, nobody reads them, and the next
-- new copy deletes them. complete is false while a stream is being written
-- and stays false when the mirror gave up on it.
CREATE SEQUENCE run_file_gen;

CREATE TABLE run_file_head (
    dir        text        NOT NULL,
    name       text        NOT NULL,
    gen        bigint      NOT NULL,
    complete   boolean     NOT NULL DEFAULT false,
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (dir, name)
);

-- One copy is the rows of (dir, name, gen) in seq order; chunk 0 always
-- exists, so an empty file is one empty row. Values above ~2 KiB are
-- TOAST-compressed (pglz), which is why streams are stored in chunks of up to
-- 256 KiB rather than per write.
CREATE TABLE run_file (
    dir  text    NOT NULL,
    name text    NOT NULL,
    gen  bigint  NOT NULL,
    seq  integer NOT NULL,
    data bytea   NOT NULL,
    PRIMARY KEY (dir, name, gen, seq)
);

-- rundb_state: small markers, e.g. that the one-time backfill of the files
-- that predate this table has finished.
CREATE TABLE rundb_state (
    key   text PRIMARY KEY,
    value text NOT NULL
);
