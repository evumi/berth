CREATE TABLE service_edge_cache (
 service_id TEXT PRIMARY KEY REFERENCES services(id) ON DELETE CASCADE,
 org_id TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
 settings BLOB NOT NULL
);
CREATE INDEX service_edge_cache_org ON service_edge_cache(org_id, service_id);
