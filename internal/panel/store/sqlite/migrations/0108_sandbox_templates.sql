-- Org-scoped custom sandbox templates: reusable presets with image, resource bounds,
-- network policy, and encrypted default environment variables.

CREATE TABLE sandbox_templates (
    id                     TEXT PRIMARY KEY,
    org_id                 TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    created_by             TEXT NOT NULL DEFAULT '',
    name                   TEXT NOT NULL,
    description            TEXT NOT NULL DEFAULT '',
    image                  TEXT NOT NULL,
    registry_credential_id TEXT NOT NULL DEFAULT '',
    cpu_milli              INTEGER NOT NULL DEFAULT 1000,
    memory_mb              INTEGER NOT NULL DEFAULT 512,
    disk_mb                INTEGER NOT NULL DEFAULT 256,
    pids_limit             INTEGER NOT NULL DEFAULT 256,
    network_mode           TEXT NOT NULL DEFAULT 'isolated',
    egress_allowlist_json  TEXT NOT NULL DEFAULT '[]',
    runtime_mode           TEXT NOT NULL DEFAULT 'runsc',
    rootfs_mode            TEXT NOT NULL DEFAULT 'readonly',
    idle_timeout_seconds   INTEGER NOT NULL DEFAULT 300,
    env_ciphertext         BLOB NOT NULL DEFAULT X'',
    env_nonce              BLOB NOT NULL DEFAULT X'',
    env_meta_json          TEXT NOT NULL DEFAULT '[]',
    created_at             INTEGER NOT NULL,
    updated_at             INTEGER NOT NULL
);
CREATE UNIQUE INDEX sandbox_templates_org_name ON sandbox_templates(org_id, lower(name));
CREATE INDEX sandbox_templates_org_created ON sandbox_templates(org_id, created_at DESC);
