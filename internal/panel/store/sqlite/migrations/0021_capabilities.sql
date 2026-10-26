-- Project capabilities and the project's platform-managed Valkey (ARCHITECTURE "Project
-- capabilities and Valkey").

-- A service the platform runs for the project ('valkey'); '' for every user service. Set on
-- insert, never updated.
ALTER TABLE services ADD COLUMN platform TEXT NOT NULL DEFAULT '';

-- Enabled capabilities: one row per (project, capability) that is on.
CREATE TABLE project_capabilities (
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    org_id     TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    name       TEXT NOT NULL CHECK (name IN ('cron', 'kv', 'queues', 'alarms')),
    enabled_at INTEGER NOT NULL,
    enabled_by TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (project_id, name)
);
CREATE INDEX project_capabilities_org ON project_capabilities(org_id, project_id);

-- The project's Valkey. service_id has no foreign key: the teardown deletes the service before
-- this row goes.
CREATE TABLE project_valkeys (
    project_id      TEXT PRIMARY KEY REFERENCES projects(id) ON DELETE CASCADE,
    org_id          TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    service_id      TEXT NOT NULL,
    status          TEXT NOT NULL CHECK (status IN ('provisioning', 'ready', 'failed', 'deleting')),
    error           TEXT NOT NULL DEFAULT '',
    memory_limit_mb INTEGER NOT NULL,
    used_bytes      INTEGER NOT NULL DEFAULT 0,
    created_at      INTEGER NOT NULL,
    updated_at      INTEGER NOT NULL
);
CREATE INDEX project_valkeys_org ON project_valkeys(org_id);

-- One ACL user per environment; the password is sealed with the org DEK.
CREATE TABLE valkey_users (
    environment_id TEXT PRIMARY KEY REFERENCES environments(id) ON DELETE CASCADE,
    project_id     TEXT NOT NULL REFERENCES project_valkeys(project_id) ON DELETE CASCADE,
    org_id         TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    username       TEXT NOT NULL,
    secret_cipher  BLOB NOT NULL,
    secret_nonce   BLOB NOT NULL,
    created_at     INTEGER NOT NULL
);
CREATE INDEX valkey_users_org ON valkey_users(org_id, project_id);
