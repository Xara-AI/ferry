-- ferry schema v1.
--
-- Timestamps are TEXT in UTC RFC3339 (with nanoseconds), NULL when unset.
-- List-valued settings (exclude patterns, build output paths, notification
-- events) are JSON arrays in TEXT columns. Command lists get their own table
-- because they are ordered and replaced as a whole.

CREATE TABLE projects (
    id                  INTEGER PRIMARY KEY,
    name                TEXT    NOT NULL UNIQUE,
    repo_url            TEXT    NOT NULL,
    deploy_key_private  BLOB    NOT NULL,
    deploy_key_public   TEXT    NOT NULL,
    webhook_secret      TEXT    NOT NULL,
    build_output_paths  TEXT    NOT NULL DEFAULT '[]',
    created_at          TEXT    NOT NULL,
    updated_at          TEXT    NOT NULL
);

CREATE TABLE servers (
    id                 INTEGER PRIMARY KEY,
    project_id         INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    name               TEXT    NOT NULL,
    host               TEXT    NOT NULL,
    port               INTEGER NOT NULL DEFAULT 22,
    username           TEXT    NOT NULL,
    ssh_key_private    BLOB    NOT NULL,
    ssh_key_public     TEXT    NOT NULL,
    host_key           TEXT    NOT NULL DEFAULT '',  -- confirmed key, authorized_keys format
    host_key_seen      TEXT    NOT NULL DEFAULT '',  -- last presented key that is not confirmed
    host_key_seen_at   TEXT,
    remote_path        TEXT    NOT NULL,
    branch             TEXT    NOT NULL,
    auto_deploy        INTEGER NOT NULL DEFAULT 0,
    subdirectory       TEXT    NOT NULL DEFAULT '',
    exclude_patterns   TEXT    NOT NULL DEFAULT '[]',
    current_revision   TEXT    NOT NULL DEFAULT '',
    transfer_strategy  TEXT    NOT NULL DEFAULT 'incremental',
    locale             TEXT    NOT NULL DEFAULT 'C.UTF-8',
    created_at         TEXT    NOT NULL,
    updated_at         TEXT    NOT NULL,
    UNIQUE (project_id, name)
);

-- kind: build (project_id set, server_id NULL), before / after (server_id set).
CREATE TABLE commands (
    id               INTEGER PRIMARY KEY,
    project_id       INTEGER REFERENCES projects(id) ON DELETE CASCADE,
    server_id        INTEGER REFERENCES servers(id) ON DELETE CASCADE,
    kind             TEXT    NOT NULL CHECK (kind IN ('build', 'before', 'after')),
    position         INTEGER NOT NULL,
    name             TEXT    NOT NULL,
    run              TEXT    NOT NULL,
    timeout_seconds  INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX commands_project ON commands(project_id, kind, position);
CREATE INDEX commands_server ON commands(server_id, kind, position);

-- project_id NULL = global notification.
CREATE TABLE notifications (
    id          INTEGER PRIMARY KEY,
    project_id  INTEGER REFERENCES projects(id) ON DELETE CASCADE,
    name        TEXT    NOT NULL DEFAULT '',
    url         TEXT    NOT NULL,
    format      TEXT    NOT NULL CHECK (format IN ('generic', 'discord')),
    events      TEXT    NOT NULL DEFAULT '[]',
    enabled     INTEGER NOT NULL DEFAULT 1,
    created_at  TEXT    NOT NULL,
    updated_at  TEXT    NOT NULL
);

CREATE TABLE deployments (
    id                INTEGER PRIMARY KEY,
    project_id        INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    server_id         INTEGER NOT NULL REFERENCES servers(id) ON DELETE CASCADE,
    status            TEXT    NOT NULL,
    trigger           TEXT    NOT NULL,
    triggered_by      TEXT    NOT NULL DEFAULT '',
    revision          TEXT    NOT NULL,              -- what was asked for: sha, branch or tag
    start_revision    TEXT    NOT NULL DEFAULT '',
    end_revision      TEXT    NOT NULL DEFAULT '',
    failed_step       TEXT    NOT NULL DEFAULT '',
    error             TEXT    NOT NULL DEFAULT '',
    cancel_requested  INTEGER NOT NULL DEFAULT 0,
    queued_at         TEXT    NOT NULL,
    started_at        TEXT,
    finished_at       TEXT
);
CREATE INDEX deployments_server ON deployments(server_id, id);
CREATE INDEX deployments_status ON deployments(status);

CREATE TABLE deployment_steps (
    deployment_id  INTEGER NOT NULL REFERENCES deployments(id) ON DELETE CASCADE,
    position       INTEGER NOT NULL,
    name           TEXT    NOT NULL,
    status         TEXT    NOT NULL,
    message        TEXT    NOT NULL DEFAULT '',
    started_at     TEXT,
    finished_at    TEXT,
    PRIMARY KEY (deployment_id, position)
);

CREATE TABLE deployment_files (
    deployment_id  INTEGER NOT NULL REFERENCES deployments(id) ON DELETE CASCADE,
    position       INTEGER NOT NULL,
    action         TEXT    NOT NULL CHECK (action IN ('upload', 'delete')),
    path           TEXT    NOT NULL,
    PRIMARY KEY (deployment_id, position)
);

CREATE TABLE tokens (
    id            INTEGER PRIMARY KEY,
    name          TEXT    NOT NULL UNIQUE,
    scope         TEXT    NOT NULL CHECK (scope IN ('read', 'operate', 'admin')),
    hash          TEXT    NOT NULL UNIQUE,   -- hex sha256 of the token; the token itself is never stored
    created_at    TEXT    NOT NULL,
    last_used_at  TEXT
);
