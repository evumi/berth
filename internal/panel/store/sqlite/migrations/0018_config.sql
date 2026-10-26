-- Project config (ARCHITECTURE "Config"): one canonical JSON document per environment, its
-- recent versions, and the token apps of the environment read it with. Everything cascades
-- with the environment, the project and the org.
CREATE TABLE config_documents (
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
CREATE INDEX config_documents_org ON config_documents(org_id);

CREATE TABLE config_versions (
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
CREATE INDEX config_versions_org ON config_versions(org_id);

-- token_hash is SHA-256 of the token; token_cipher/nonce a copy sealed with the org DEK so new
-- containers can be given it. prev_hash is a rotated token, valid until prev_valid_until.
CREATE TABLE config_tokens (
    environment_id   TEXT PRIMARY KEY REFERENCES environments(id) ON DELETE CASCADE,
    org_id           TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    project_id       TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    token_hash       BLOB NOT NULL UNIQUE,
    token_cipher     BLOB NOT NULL,
    token_nonce      BLOB NOT NULL,
    created_at       INTEGER NOT NULL,
    prev_hash        BLOB,
    prev_valid_until INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX config_tokens_org ON config_tokens(org_id, project_id);
CREATE INDEX config_tokens_prev ON config_tokens(prev_hash) WHERE prev_hash IS NOT NULL;
