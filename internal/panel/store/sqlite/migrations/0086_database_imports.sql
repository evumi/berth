-- Database dump imports (ARCHITECTURE "Database import"): one row per import into a database
-- service. preflight and options are JSON. No secrets: the auth header of a URL source lives
-- only in panel memory during the download, and source_url keeps scheme, host and path only.
CREATE TABLE database_imports (
    id             TEXT PRIMARY KEY,
    org_id         TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    service_id     TEXT NOT NULL REFERENCES services(id) ON DELETE CASCADE,
    environment_id TEXT NOT NULL DEFAULT '',
    status         TEXT NOT NULL,
    source         TEXT NOT NULL,
    filename       TEXT NOT NULL DEFAULT '',
    source_url     TEXT NOT NULL DEFAULT '',
    size_bytes     INTEGER NOT NULL DEFAULT 0,
    format         TEXT NOT NULL DEFAULT '',
    preflight      TEXT NOT NULL DEFAULT '{}',
    options        TEXT NOT NULL DEFAULT '{}',
    backup_id      TEXT NOT NULL DEFAULT '',
    applied_bytes  INTEGER NOT NULL DEFAULT 0,
    error          TEXT NOT NULL DEFAULT '',
    log            TEXT NOT NULL DEFAULT '',
    created_by     TEXT NOT NULL DEFAULT '',
    started_by     TEXT NOT NULL DEFAULT '',
    created_at     INTEGER NOT NULL,
    started_at     INTEGER NOT NULL DEFAULT 0,
    finished_at    INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX database_imports_org_svc ON database_imports(org_id, service_id, created_at);
-- One unfinished import per database service: bounds staging disk use, and two concurrent
-- creates cannot both pass the manager's check.
CREATE UNIQUE INDEX database_imports_one_pending ON database_imports(service_id)
    WHERE status IN ('uploading', 'downloading', 'ready', 'running');
