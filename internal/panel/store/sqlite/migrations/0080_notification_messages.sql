-- Telegram widget cards edited in place: which message a channel sent for one subject
-- (a deployment, an alert incident). Ids only. Not tied to notification_channels by a foreign
-- key, because saving the channel list replaces its rows; writes check the channel instead.
CREATE TABLE notification_messages (
    org_id     TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    channel_id TEXT NOT NULL,
    ref        TEXT NOT NULL,
    chat_id    TEXT NOT NULL,
    message_id INTEGER NOT NULL,
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL,
    PRIMARY KEY (org_id, channel_id, ref)
);
CREATE INDEX notification_messages_age ON notification_messages(org_id, updated_at);
