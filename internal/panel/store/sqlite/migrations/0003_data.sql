-- P2 data and ecosystem: backup targets and runs, database links, notification channels.

CREATE TABLE backup_targets (
    org_id         TEXT PRIMARY KEY REFERENCES orgs(id) ON DELETE CASCADE,
    endpoint       TEXT NOT NULL,
    region         TEXT NOT NULL DEFAULT '',
    bucket         TEXT NOT NULL,
    prefix         TEXT NOT NULL DEFAULT '',
    access_key     TEXT NOT NULL,
    secret_cipher  BLOB NOT NULL,
    secret_nonce   BLOB NOT NULL,
    secret_last4   TEXT NOT NULL DEFAULT '',
    retention_days INTEGER NOT NULL DEFAULT 0,
    updated_by     TEXT NOT NULL DEFAULT '',
    updated_at     INTEGER NOT NULL
);

CREATE TABLE backups (
    id             TEXT PRIMARY KEY,
    org_id         TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    service_id     TEXT NOT NULL REFERENCES services(id) ON DELETE CASCADE,
    environment_id TEXT NOT NULL DEFAULT '',
    status         TEXT NOT NULL,
    trigger        TEXT NOT NULL DEFAULT '',
    object_key     TEXT NOT NULL DEFAULT '',
    size_bytes     INTEGER NOT NULL DEFAULT 0,
    error          TEXT NOT NULL DEFAULT '',
    created_by     TEXT NOT NULL DEFAULT '',
    created_at     INTEGER NOT NULL,
    finished_at    INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX backups_org_svc ON backups(org_id, service_id, created_at);

CREATE TABLE backup_schedules (
    service_id TEXT PRIMARY KEY REFERENCES services(id) ON DELETE CASCADE,
    org_id     TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    hour       INTEGER NOT NULL CHECK (hour BETWEEN -1 AND 23)
);

CREATE TABLE service_links (
    org_id      TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    database_id TEXT NOT NULL REFERENCES services(id) ON DELETE CASCADE,
    service_id  TEXT NOT NULL REFERENCES services(id) ON DELETE CASCADE,
    created_at  INTEGER NOT NULL,
    PRIMARY KEY (database_id, service_id)
);
CREATE INDEX service_links_org ON service_links(org_id, database_id);

CREATE TABLE notification_channels (
    id            TEXT PRIMARY KEY,
    org_id        TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    kind          TEXT NOT NULL CHECK (kind IN ('webhook', 'slack', 'telegram', 'email')),
    target        TEXT NOT NULL DEFAULT '',
    secret_cipher BLOB,
    secret_nonce  BLOB,
    secret_last4  TEXT NOT NULL DEFAULT '',
    events        TEXT NOT NULL DEFAULT '[]', -- JSON []string
    created_at    INTEGER NOT NULL,
    updated_at    INTEGER NOT NULL
);
CREATE INDEX notification_channels_org ON notification_channels(org_id);

CREATE TABLE notification_settings (
    org_id   TEXT PRIMARY KEY REFERENCES orgs(id) ON DELETE CASCADE,
    language TEXT NOT NULL DEFAULT 'zh' CHECK (language IN ('zh', 'en'))
);
