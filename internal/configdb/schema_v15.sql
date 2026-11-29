-- configdb schema v15: the Web UI store (agentloop#1516 C3).
--
-- Users and their passkeys, pending registrations, sessions, WebAuthn
-- challenges, API tokens, SSH keys and forge identities used to be one JSON
-- file each under <data>/webui. Litestream only replicates this SQLite file, so
-- that state had no backup. Each row is one of those records, unchanged:
-- `kind` is the old sub-directory (users, sessions, tokens, ...), `key` the old
-- file name without .json, `data` the JSON document. The Web UI store
-- (internal/webui/store) keeps all logic; this table only stores bytes.
CREATE TABLE webui_object (
    kind TEXT NOT NULL,
    key  TEXT NOT NULL,
    data BLOB NOT NULL,
    PRIMARY KEY (kind, key)
) WITHOUT ROWID;
