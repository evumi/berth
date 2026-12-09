-- A service's own entrypoint (JSON argv; null: the image's) and its config files: files the
-- panel writes into the container before it starts. Like variables they belong to one
-- (environment, service) and are encrypted with the org DEK; only metadata (path, mode,
-- owner, size) is readable.
ALTER TABLE services ADD COLUMN entrypoint TEXT NOT NULL DEFAULT 'null';

CREATE TABLE service_files (
    id             TEXT PRIMARY KEY,
    org_id         TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    project_id     TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    environment_id TEXT NOT NULL REFERENCES environments(id) ON DELETE CASCADE,
    service_id     TEXT NOT NULL REFERENCES services(id) ON DELETE CASCADE,
    path           TEXT NOT NULL,
    mode           INTEGER NOT NULL DEFAULT 292,
    uid            INTEGER NOT NULL DEFAULT 0,
    gid            INTEGER NOT NULL DEFAULT 0,
    size           INTEGER NOT NULL,
    ciphertext     BLOB NOT NULL,
    nonce          BLOB NOT NULL,
    updated_by     TEXT NOT NULL DEFAULT '',
    updated_at     INTEGER NOT NULL,
    UNIQUE (environment_id, service_id, path)
);
CREATE INDEX service_files_service ON service_files(org_id, service_id, environment_id);
