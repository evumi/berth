-- Zero-container static site hosting: org static storage quota, service static config,
-- deployment static bundle metadata, per-org static storage backend overrides, and bundle tracking.
ALTER TABLE orgs ADD COLUMN max_static_mb BIGINT NOT NULL DEFAULT 0;

ALTER TABLE services ADD COLUMN static_config TEXT NOT NULL DEFAULT '';

ALTER TABLE deployments ADD COLUMN static_bundle_id TEXT NOT NULL DEFAULT '';
ALTER TABLE deployments ADD COLUMN static_bundle_sha256 TEXT NOT NULL DEFAULT '';
ALTER TABLE deployments ADD COLUMN static_bundle_size BIGINT NOT NULL DEFAULT 0;
ALTER TABLE deployments ADD COLUMN static_file_count BIGINT NOT NULL DEFAULT 0;
ALTER TABLE deployments ADD COLUMN static_storage_backend TEXT NOT NULL DEFAULT '';
ALTER TABLE deployments ADD COLUMN static_storage_key TEXT NOT NULL DEFAULT '';
ALTER TABLE deployments ADD COLUMN static_rules_json TEXT NOT NULL DEFAULT '';

CREATE TABLE static_storage_configs (
    org_id        TEXT PRIMARY KEY REFERENCES orgs(id) ON DELETE CASCADE,
    backend       TEXT NOT NULL DEFAULT '',
    project_id    TEXT NOT NULL DEFAULT '',
    bucket        TEXT NOT NULL DEFAULT '',
    endpoint      TEXT NOT NULL DEFAULT '',
    region        TEXT NOT NULL DEFAULT '',
    prefix        TEXT NOT NULL DEFAULT '',
    access_key    TEXT NOT NULL DEFAULT '',
    secret_cipher BYTEA NOT NULL DEFAULT '\x'::bytea,
    secret_nonce  BYTEA NOT NULL DEFAULT '\x'::bytea,
    secret_last4  TEXT NOT NULL DEFAULT '',
    retain_count  BIGINT NOT NULL DEFAULT 0,
    updated_by    TEXT NOT NULL DEFAULT '',
    updated_at    BIGINT NOT NULL DEFAULT 0
);

CREATE TABLE static_bundles (
    deployment_id       TEXT PRIMARY KEY REFERENCES deployments(id) ON DELETE CASCADE,
    org_id              TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    service_id          TEXT NOT NULL REFERENCES services(id) ON DELETE CASCADE,
    environment_id      TEXT NOT NULL REFERENCES environments(id) ON DELETE CASCADE,
    sha256              TEXT NOT NULL,
    size_bytes          BIGINT NOT NULL DEFAULT 0,
    file_count          BIGINT NOT NULL DEFAULT 0,
    backend             TEXT NOT NULL DEFAULT 'local',
    storage_key         TEXT NOT NULL DEFAULT '',
    storage_meta_cipher BYTEA NOT NULL DEFAULT '\x'::bytea,
    storage_meta_nonce  BYTEA NOT NULL DEFAULT '\x'::bytea,
    created_at          BIGINT NOT NULL
);
CREATE INDEX static_bundles_org ON static_bundles(org_id);
CREATE INDEX static_bundles_svc_env ON static_bundles(org_id, service_id, environment_id, created_at);
