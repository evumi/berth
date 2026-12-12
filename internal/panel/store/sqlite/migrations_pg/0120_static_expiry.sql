ALTER TABLE services ADD COLUMN static_expired_at BIGINT;
CREATE INDEX services_pending_static_expiry ON services(org_id)
    WHERE kind = 'static' AND deleting_at = 0 AND static_expired_at IS NULL;
