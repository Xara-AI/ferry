-- v0.3 item 1: incremental build outputs. After a successful deploy, the
-- build output files it shipped (path, size, SHA-256) are kept per server,
-- so the next deploy uploads only what changed and deletes what is gone.
-- files is a gzip-compressed JSON list; output_paths is the project's
-- build output paths when the manifest was written (a change means the
-- manifest no longer applies).

CREATE TABLE build_manifests (
    server_id      INTEGER PRIMARY KEY REFERENCES servers(id) ON DELETE CASCADE,
    deployment_id  INTEGER NOT NULL,
    output_paths   TEXT    NOT NULL,
    file_count     INTEGER NOT NULL,
    files          BLOB    NOT NULL,
    created_at     TEXT    NOT NULL
);

-- A deploy can ask to ignore the manifest and upload every build output.
ALTER TABLE deployments ADD COLUMN full_build_upload INTEGER NOT NULL DEFAULT 0;
