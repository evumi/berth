-- Hardware is reported in Hello, independently of heartbeat last_seen.
-- Existing rows have no trustworthy capacity sample time until the next Hello.
ALTER TABLE nodes ADD COLUMN capacity_reported_at INTEGER NOT NULL DEFAULT 0;
