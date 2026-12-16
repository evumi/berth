CREATE TABLE flag_documents (
    environment_id TEXT PRIMARY KEY REFERENCES environments(id) ON DELETE CASCADE,
    org_id         TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    project_id     TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    version        BIGINT NOT NULL,
    digest         TEXT NOT NULL,
    document       BYTEA NOT NULL,
    size           BIGINT NOT NULL,
    updated_at     BIGINT NOT NULL,
    updated_by     TEXT NOT NULL DEFAULT ''
);
CREATE INDEX flag_documents_org ON flag_documents(org_id);

CREATE TABLE flag_versions (
    environment_id TEXT NOT NULL REFERENCES environments(id) ON DELETE CASCADE,
    org_id         TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    version        BIGINT NOT NULL,
    digest         TEXT NOT NULL,
    document       BYTEA NOT NULL,
    size           BIGINT NOT NULL,
    action         TEXT NOT NULL,
    source_version BIGINT NOT NULL DEFAULT 0,
    created_at     BIGINT NOT NULL,
    created_by     TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (environment_id, version)
);
CREATE INDEX flag_versions_org ON flag_versions(org_id);

CREATE TABLE platform_feature_flags (
    flag_key         TEXT PRIMARY KEY,
    name             TEXT NOT NULL DEFAULT '',
    description      TEXT NOT NULL DEFAULT '',
    status           TEXT NOT NULL DEFAULT 'off',
    percentage_bps   BIGINT NOT NULL DEFAULT 0,
    variants_json    TEXT NOT NULL DEFAULT '{}',
    payloads_json    TEXT NOT NULL DEFAULT '{}',
    salt             TEXT NOT NULL,
    allow_internal   BIGINT NOT NULL DEFAULT 0,
    internal_access  BIGINT NOT NULL DEFAULT 0,
    internal_variant TEXT NOT NULL DEFAULT '',
    holdout_required BIGINT NOT NULL DEFAULT 0,
    rules_json       TEXT NOT NULL DEFAULT '[]',
    updated_at       BIGINT NOT NULL,
    updated_by       TEXT NOT NULL DEFAULT ''
);

CREATE TABLE org_feature_flags (
    org_id     TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    flag_key   TEXT NOT NULL,
    variant    TEXT NOT NULL DEFAULT 'treatment',
    updated_at BIGINT NOT NULL,
    updated_by TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (org_id, flag_key)
);
CREATE INDEX org_feature_flags_key ON org_feature_flags(flag_key, org_id);
