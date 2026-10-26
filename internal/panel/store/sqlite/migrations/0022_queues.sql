-- Queues and alarms (ARCHITECTURE "Queues and alarms"). Definitions per environment (a
-- preview starts with a copy of production's); messages live in the project's Valkey.
CREATE TABLE queues (
    environment_id      TEXT NOT NULL REFERENCES environments(id) ON DELETE CASCADE,
    project_id          TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    org_id              TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    name                TEXT NOT NULL,
    mode                TEXT NOT NULL CHECK (mode IN ('push', 'pull')),
    -- NULL once the service is deleted: messages wait until the queue gets a consumer.
    consumer_service_id TEXT REFERENCES services(id) ON DELETE SET NULL,
    path                TEXT NOT NULL DEFAULT '',
    max_batch_size      INTEGER NOT NULL DEFAULT 10,
    max_batch_timeout   INTEGER NOT NULL DEFAULT 5,
    concurrency         INTEGER NOT NULL,
    max_attempts        INTEGER NOT NULL,
    timeout_seconds     INTEGER NOT NULL,
    retention_seconds   INTEGER NOT NULL,
    created_by          TEXT NOT NULL DEFAULT '',
    created_at          INTEGER NOT NULL,
    updated_at          INTEGER NOT NULL,
    PRIMARY KEY (environment_id, name)
);
CREATE INDEX queues_org ON queues(org_id, project_id);

-- Secrets the platform generates per environment, sealed with the org DEK: the signing secret
-- (BERTH_SIGNING_SECRET) and the key that seals queue message payloads.
CREATE TABLE env_platform_secrets (
    environment_id TEXT NOT NULL REFERENCES environments(id) ON DELETE CASCADE,
    project_id     TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    org_id         TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    purpose        TEXT NOT NULL CHECK (purpose IN ('signing', 'queue-key')),
    secret_cipher  BLOB NOT NULL,
    secret_nonce   BLOB NOT NULL,
    created_at     INTEGER NOT NULL,
    PRIMARY KEY (environment_id, purpose)
);
CREATE INDEX env_platform_secrets_org ON env_platform_secrets(org_id, project_id);
