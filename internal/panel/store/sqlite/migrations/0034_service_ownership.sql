ALTER TABLE services ADD COLUMN owner_service_id TEXT NOT NULL DEFAULT '';
CREATE INDEX services_owner ON services(org_id, owner_service_id);
