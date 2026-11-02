ALTER TABLE nodes ADD COLUMN region TEXT NOT NULL DEFAULT '';
CREATE TABLE service_geo_routing (
 service_id TEXT PRIMARY KEY REFERENCES services(id) ON DELETE CASCADE,
 org_id TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
 settings BLOB NOT NULL
);
CREATE INDEX service_geo_routing_org ON service_geo_routing(org_id, service_id);
