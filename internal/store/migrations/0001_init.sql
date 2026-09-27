-- Timestamps are Unix nanoseconds (UTC). JSON columns hold the v1alpha1 types.

CREATE TABLE repositories (
    name       TEXT PRIMARY KEY,
    meta       TEXT    NOT NULL DEFAULT '{}', -- metadata labels and annotations
    spec       TEXT    NOT NULL,
    status     TEXT    NOT NULL DEFAULT '{}',
    generation INTEGER NOT NULL,
    created    INTEGER NOT NULL,
    updated    INTEGER NOT NULL
);

CREATE TABLE runners (
    id           TEXT PRIMARY KEY,
    repo         TEXT    NOT NULL REFERENCES repositories(name) ON DELETE CASCADE,
    container_id TEXT    NOT NULL DEFAULT '',
    lease_id     TEXT    NOT NULL DEFAULT '',
    ticket_mem   INTEGER NOT NULL DEFAULT 0,
    state        TEXT    NOT NULL,
    job_id       TEXT    NOT NULL DEFAULT '',
    job_name     TEXT    NOT NULL DEFAULT '',
    workflow_ref TEXT    NOT NULL DEFAULT '',
    created      INTEGER NOT NULL,
    started      INTEGER,
    finished     INTEGER,
    exit_code    INTEGER,
    infra        INTEGER NOT NULL DEFAULT 0,
    reason       TEXT    NOT NULL DEFAULT ''
);
CREATE INDEX runners_repo_created ON runners(repo, created);
CREATE INDEX runners_state ON runners(state);

-- Events have no foreign key: they outlive their repository for audit.
CREATE TABLE events (
    id      INTEGER PRIMARY KEY AUTOINCREMENT,
    time    INTEGER NOT NULL,
    repo    TEXT    NOT NULL DEFAULT '',
    type    TEXT    NOT NULL,
    reason  TEXT    NOT NULL,
    message TEXT    NOT NULL
);
CREATE INDEX events_repo_id ON events(repo, id);
