-- Alert silences, per-project notification routing, PagerDuty/Ntfy/Gotify channels,
-- and ChatOps user identity bindings.

CREATE TABLE alert_silences (
    id         TEXT PRIMARY KEY,
    org_id     TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    rule_id    TEXT NOT NULL DEFAULT '',
    project_id TEXT NOT NULL DEFAULT '',
    service_id TEXT NOT NULL DEFAULT '',
    kind       TEXT NOT NULL DEFAULT '',
    reason     TEXT NOT NULL DEFAULT '',
    starts_at  INTEGER NOT NULL,
    ends_at    INTEGER NOT NULL,
    created_by TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL
);
CREATE INDEX alert_silences_org_ends ON alert_silences(org_id, ends_at);

ALTER TABLE alert_incidents ADD COLUMN silenced INTEGER NOT NULL DEFAULT 0;

CREATE TABLE notification_channels_new (
    id            TEXT PRIMARY KEY,
    org_id        TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    kind          TEXT NOT NULL CHECK (kind IN ('webhook', 'slack', 'telegram', 'email', 'discord', 'feishu', 'dingtalk', 'wecom', 'honk', 'pagerduty', 'ntfy', 'gotify')),
    target        TEXT NOT NULL DEFAULT '',
    secret_cipher BLOB,
    secret_nonce  BLOB,
    secret_last4  TEXT NOT NULL DEFAULT '',
    events        TEXT NOT NULL DEFAULT '[]',
    created_at    INTEGER NOT NULL,
    updated_at    INTEGER NOT NULL,
    format        TEXT NOT NULL DEFAULT 'text' CHECK (format IN ('text', 'widget')),
    project_ids   TEXT NOT NULL DEFAULT '[]'
);
INSERT INTO notification_channels_new (id, org_id, kind, target, secret_cipher, secret_nonce, secret_last4, events, created_at, updated_at, format, project_ids)
SELECT id, org_id, kind, target, secret_cipher, secret_nonce, secret_last4, events, created_at, updated_at, format, '[]'
FROM notification_channels;
DROP TABLE notification_channels;
ALTER TABLE notification_channels_new RENAME TO notification_channels;
CREATE INDEX notification_channels_org ON notification_channels(org_id);

CREATE TABLE user_chat_identities (
    id               TEXT PRIMARY KEY,
    user_id          TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    provider         TEXT NOT NULL CHECK (provider IN ('telegram', 'slack', 'feishu')),
    workspace_id     TEXT NOT NULL DEFAULT '',
    external_user_id TEXT NOT NULL,
    display_name     TEXT NOT NULL DEFAULT '',
    created_at       INTEGER NOT NULL
);
CREATE UNIQUE INDEX user_chat_identities_external ON user_chat_identities(provider, workspace_id, external_user_id);
CREATE INDEX user_chat_identities_user ON user_chat_identities(user_id);

CREATE TABLE chat_identity_pairings (
    code_hash  BLOB PRIMARY KEY,
    user_id    TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    provider   TEXT NOT NULL CHECK (provider IN ('telegram', 'slack', 'feishu')),
    expires_at INTEGER NOT NULL,
    created_at INTEGER NOT NULL
);
CREATE INDEX chat_identity_pairings_user ON chat_identity_pairings(user_id);
