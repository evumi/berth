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
    starts_at  BIGINT NOT NULL,
    ends_at    BIGINT NOT NULL,
    created_by TEXT NOT NULL DEFAULT '',
    created_at BIGINT NOT NULL
);
CREATE INDEX alert_silences_org_ends ON alert_silences(org_id, ends_at);

ALTER TABLE alert_incidents ADD COLUMN silenced BIGINT NOT NULL DEFAULT 0;

ALTER TABLE notification_channels DROP CONSTRAINT IF EXISTS notification_channels_kind_check;
ALTER TABLE notification_channels ADD CONSTRAINT notification_channels_kind_check CHECK (kind IN ('webhook', 'slack', 'telegram', 'email', 'discord', 'feishu', 'dingtalk', 'wecom', 'honk', 'pagerduty', 'ntfy', 'gotify'));
ALTER TABLE notification_channels ADD COLUMN project_ids TEXT NOT NULL DEFAULT '[]';

CREATE TABLE user_chat_identities (
    id               TEXT PRIMARY KEY,
    user_id          TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    provider         TEXT NOT NULL CHECK (provider IN ('telegram', 'slack', 'feishu')),
    workspace_id     TEXT NOT NULL DEFAULT '',
    external_user_id TEXT NOT NULL,
    display_name     TEXT NOT NULL DEFAULT '',
    created_at       BIGINT NOT NULL
);
CREATE UNIQUE INDEX user_chat_identities_external ON user_chat_identities(provider, workspace_id, external_user_id);
CREATE INDEX user_chat_identities_user ON user_chat_identities(user_id);

CREATE TABLE chat_identity_pairings (
    code_hash  BYTEA PRIMARY KEY,
    user_id    TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    provider   TEXT NOT NULL CHECK (provider IN ('telegram', 'slack', 'feishu')),
    expires_at BIGINT NOT NULL,
    created_at BIGINT NOT NULL
);
CREATE INDEX chat_identity_pairings_user ON chat_identity_pairings(user_id);
