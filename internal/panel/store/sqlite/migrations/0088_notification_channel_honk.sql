-- Notification channels learn Honk (github.com/evumi/honk), a Telegram-style push gateway.
CREATE TABLE notification_channels_new (
    id            TEXT PRIMARY KEY,
    org_id        TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    kind          TEXT NOT NULL CHECK (kind IN ('webhook', 'slack', 'telegram', 'email', 'discord', 'feishu', 'dingtalk', 'wecom', 'honk')),
    target        TEXT NOT NULL DEFAULT '',
    secret_cipher BLOB,
    secret_nonce  BLOB,
    secret_last4  TEXT NOT NULL DEFAULT '',
    events        TEXT NOT NULL DEFAULT '[]', -- JSON []string
    created_at    INTEGER NOT NULL,
    updated_at    INTEGER NOT NULL,
    format        TEXT NOT NULL DEFAULT 'text' CHECK (format IN ('text', 'widget'))
);
INSERT INTO notification_channels_new SELECT id, org_id, kind, target, secret_cipher, secret_nonce, secret_last4, events, created_at, updated_at, format FROM notification_channels;
DROP TABLE notification_channels;
ALTER TABLE notification_channels_new RENAME TO notification_channels;
CREATE INDEX notification_channels_org ON notification_channels(org_id);
