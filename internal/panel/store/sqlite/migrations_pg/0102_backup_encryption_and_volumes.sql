-- Backup envelope encryption (org_backup_keys), logical & volume backup metadata,
-- per-service volume backup settings, one-click restore tracking, and blue-green
-- volume generation tracking.

CREATE TABLE org_backup_keys (
    org_id      TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    key_version BIGINT NOT NULL,
    salt        BYTEA NOT NULL,
    kdf_mem_mib BIGINT NOT NULL,
    kdf_time    BIGINT NOT NULL,
    kdf_threads BIGINT NOT NULL,
    cipher      BYTEA NOT NULL,
    nonce       BYTEA NOT NULL,
    active      BIGINT NOT NULL DEFAULT 1,
    created_by  TEXT NOT NULL DEFAULT '',
    created_at  BIGINT NOT NULL,
    PRIMARY KEY (org_id, key_version)
);
CREATE INDEX org_backup_keys_org_active ON org_backup_keys(org_id, active);

ALTER TABLE backups ADD COLUMN backup_type   TEXT NOT NULL DEFAULT 'logical';
ALTER TABLE backups ADD COLUMN encryption    TEXT NOT NULL DEFAULT '';
ALTER TABLE backups ADD COLUMN key_version   BIGINT NOT NULL DEFAULT 0;
ALTER TABLE backups ADD COLUMN sha256        TEXT NOT NULL DEFAULT '';
ALTER TABLE backups ADD COLUMN manifest_json TEXT NOT NULL DEFAULT '';

ALTER TABLE database_pitr ADD COLUMN key_version BIGINT NOT NULL DEFAULT 0;
ALTER TABLE database_pitr_bases ADD COLUMN encryption  TEXT NOT NULL DEFAULT '';
ALTER TABLE database_pitr_bases ADD COLUMN key_version BIGINT NOT NULL DEFAULT 0;

CREATE TABLE service_backup_settings (
    org_id           TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    service_id       TEXT NOT NULL REFERENCES services(id) ON DELETE CASCADE,
    consistency_mode TEXT NOT NULL DEFAULT 'online',
    exclude_globs    TEXT NOT NULL DEFAULT '[]',
    updated_by       TEXT NOT NULL DEFAULT '',
    updated_at       BIGINT NOT NULL,
    PRIMARY KEY (service_id)
);
CREATE INDEX service_backup_settings_org ON service_backup_settings(org_id);

CREATE TABLE backup_restores (
    id                    TEXT PRIMARY KEY,
    org_id                TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    backup_id             TEXT NOT NULL DEFAULT '',
    source_service_id     TEXT NOT NULL REFERENCES services(id) ON DELETE CASCADE,
    source_environment_id TEXT NOT NULL DEFAULT '',
    target_service_id     TEXT NOT NULL DEFAULT '',
    target_environment_id TEXT NOT NULL DEFAULT '',
    target_node_id        TEXT NOT NULL DEFAULT '',
    kind                  TEXT NOT NULL,
    status                TEXT NOT NULL,
    previous_generation   BIGINT NOT NULL DEFAULT 0,
    new_generation        BIGINT NOT NULL DEFAULT 0,
    restored_bytes        BIGINT NOT NULL DEFAULT 0,
    error                 TEXT NOT NULL DEFAULT '',
    created_by            TEXT NOT NULL DEFAULT '',
    created_at            BIGINT NOT NULL,
    updated_at            BIGINT NOT NULL,
    finished_at           BIGINT NOT NULL DEFAULT 0
);
CREATE INDEX backup_restores_svc ON backup_restores(org_id, source_service_id, created_at);
CREATE INDEX backup_restores_bak ON backup_restores(org_id, backup_id, created_at);

CREATE TABLE service_volume_generations (
    org_id         TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    service_id     TEXT NOT NULL REFERENCES services(id) ON DELETE CASCADE,
    environment_id TEXT NOT NULL REFERENCES environments(id) ON DELETE CASCADE,
    generation     BIGINT NOT NULL DEFAULT 0,
    max_generation BIGINT NOT NULL DEFAULT 0,
    updated_at     BIGINT NOT NULL,
    PRIMARY KEY (service_id, environment_id)
);
CREATE INDEX service_volume_generations_org ON service_volume_generations(org_id);
