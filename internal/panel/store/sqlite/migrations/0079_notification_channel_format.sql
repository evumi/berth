-- How a channel renders notifications: plain text (every kind) or a built-in Telegram widget
-- (telegram only; targets that cannot show widgets fall back to text at delivery time).
ALTER TABLE notification_channels ADD COLUMN format TEXT NOT NULL DEFAULT 'text' CHECK (format IN ('text', 'widget'));
