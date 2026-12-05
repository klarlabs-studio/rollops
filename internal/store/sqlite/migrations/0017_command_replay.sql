CREATE TABLE command_replay (
    owner TEXT NOT NULL,
    operation TEXT NOT NULL,
    key TEXT NOT NULL,
    fingerprint TEXT NOT NULL,
    result TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (owner, operation, key)
) WITHOUT ROWID;
