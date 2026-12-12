-- A manual pause can predate the deadline. Track which TTL was processed
-- without moving the pause timestamp or depending on audit retention.
ALTER TABLE services ADD COLUMN static_expired_at INTEGER;
CREATE INDEX services_pending_static_expiry ON services(org_id)
    WHERE kind = 'static' AND deleting_at = 0 AND static_expired_at IS NULL;
