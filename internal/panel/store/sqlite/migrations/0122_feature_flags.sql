-- Project feature flags (per-environment canonical flag ruleset with version history)
-- and Berth platform feature flags (system-wide flag definitions + per-org explicit assignments).
CREATE TABLE flag_documents (
    environment_id TEXT PRIMARY KEY REFERENCES environments(id) ON DELETE CASCADE,
    org_id         TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    project_id     TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    version        INTEGER NOT NULL,
    digest         TEXT NOT NULL,
    document       BLOB NOT NULL,
    size           INTEGER NOT NULL,
    updated_at     INTEGER NOT NULL,
    updated_by     TEXT NOT NULL DEFAULT ''
);
CREATE INDEX flag_documents_org ON flag_documents(org_id);

CREATE TABLE flag_versions (
    environment_id TEXT NOT NULL REFERENCES environments(id) ON DELETE CASCADE,
    org_id         TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    version        INTEGER NOT NULL,
    digest         TEXT NOT NULL,
    document       BLOB NOT NULL,
    size           INTEGER NOT NULL,
    action         TEXT NOT NULL,
    source_version INTEGER NOT NULL DEFAULT 0,
    created_at     INTEGER NOT NULL,
    created_by     TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (environment_id, version)
);
CREATE INDEX flag_versions_org ON flag_versions(org_id);

-- Platform-wide feature flags controlled by Platform Admins to roll out Berth features across orgs.
-- percentage_bps stores 0..10000 (0.00%..100.00% in 0.01% steps).
CREATE TABLE platform_feature_flags (
    flag_key         TEXT PRIMARY KEY,
    name             TEXT NOT NULL DEFAULT '',
    description      TEXT NOT NULL DEFAULT '',
    status           TEXT NOT NULL DEFAULT 'off',
    percentage_bps   INTEGER NOT NULL DEFAULT 0,
    variants_json    TEXT NOT NULL DEFAULT '{}',
    payloads_json    TEXT NOT NULL DEFAULT '{}',
    salt             TEXT NOT NULL,
    allow_internal   INTEGER NOT NULL DEFAULT 0,
    internal_access  INTEGER NOT NULL DEFAULT 0,
    internal_variant TEXT NOT NULL DEFAULT '',
    holdout_required INTEGER NOT NULL DEFAULT 0,
    rules_json       TEXT NOT NULL DEFAULT '[]',
    updated_at       INTEGER NOT NULL,
    updated_by       TEXT NOT NULL DEFAULT ''
);

-- Explicit per-organization platform feature flag overrides / entitlements.
CREATE TABLE org_feature_flags (
    org_id     TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    flag_key   TEXT NOT NULL,
    variant    TEXT NOT NULL DEFAULT 'treatment',
    updated_at INTEGER NOT NULL,
    updated_by TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (org_id, flag_key)
);
CREATE INDEX org_feature_flags_key ON org_feature_flags(flag_key, org_id);
