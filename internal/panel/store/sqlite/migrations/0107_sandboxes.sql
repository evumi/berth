-- Isolated ephemeral sandboxes, workspace snapshots, and org sandbox quotas
-- (docs/proposals/sandboxes.md).

ALTER TABLE orgs ADD COLUMN max_sandboxes INTEGER NOT NULL DEFAULT 0;
ALTER TABLE orgs ADD COLUMN max_sandbox_cpu_milli INTEGER NOT NULL DEFAULT 0;
ALTER TABLE orgs ADD COLUMN max_sandbox_memory_mb INTEGER NOT NULL DEFAULT 0;

CREATE TABLE sandboxes (
    id                     TEXT PRIMARY KEY,
    org_id                 TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    project_id             TEXT NOT NULL DEFAULT '',
    created_by             TEXT NOT NULL DEFAULT '',
    name                   TEXT NOT NULL DEFAULT '',
    template               TEXT NOT NULL DEFAULT '',
    image                  TEXT NOT NULL,
    registry_credential_id TEXT NOT NULL DEFAULT '',
    node_id                TEXT NOT NULL DEFAULT '',
    container_id           TEXT NOT NULL DEFAULT '',
    status                 TEXT NOT NULL,
    cpu_milli              INTEGER NOT NULL DEFAULT 1000,
    memory_mb              INTEGER NOT NULL DEFAULT 512,
    disk_mb                INTEGER NOT NULL DEFAULT 256,
    pids_limit             INTEGER NOT NULL DEFAULT 256,
    network_mode           TEXT NOT NULL DEFAULT 'isolated',
    egress_allowlist_json  TEXT NOT NULL DEFAULT '[]',
    runtime_mode           TEXT NOT NULL DEFAULT 'runsc',
    rootfs_mode            TEXT NOT NULL DEFAULT 'readonly',
    env_ciphertext         BLOB NOT NULL DEFAULT X'',
    env_nonce              BLOB NOT NULL DEFAULT X'',
    env_meta_json          TEXT NOT NULL DEFAULT '[]',
    preview_ports_json     TEXT NOT NULL DEFAULT '[]',
    from_snapshot_id       TEXT NOT NULL DEFAULT '',
    idle_timeout_seconds   INTEGER NOT NULL DEFAULT 300,
    last_activity_at       INTEGER NOT NULL DEFAULT 0,
    expires_at             INTEGER NOT NULL DEFAULT 0,
    hard_expires_at        INTEGER NOT NULL DEFAULT 0,
    error                  TEXT NOT NULL DEFAULT '',
    created_at             INTEGER NOT NULL,
    stopped_at             INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX sandboxes_org_created ON sandboxes(org_id, created_at DESC);
CREATE INDEX sandboxes_status_expires ON sandboxes(status, expires_at);
CREATE INDEX sandboxes_node_status ON sandboxes(node_id, status);

CREATE TABLE sandbox_snapshots (
    id          TEXT PRIMARY KEY,
    org_id      TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    sandbox_id  TEXT NOT NULL DEFAULT '',
    name        TEXT NOT NULL,
    template    TEXT NOT NULL DEFAULT '',
    image       TEXT NOT NULL,
    storage_key TEXT NOT NULL,
    sha256      TEXT NOT NULL DEFAULT '',
    size_bytes  INTEGER NOT NULL DEFAULT 0,
    created_by  TEXT NOT NULL DEFAULT '',
    created_at  INTEGER NOT NULL
);
CREATE INDEX sandbox_snapshots_org_created ON sandbox_snapshots(org_id, created_at DESC);
