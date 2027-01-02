-- Keys a trusted gateway in front of a service signs the visitor's address with. Sealed with the
-- org DEK.
CREATE TABLE waf_gateway_keys (
 id TEXT PRIMARY KEY,
 org_id TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
 project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
 environment_id TEXT NOT NULL REFERENCES environments(id) ON DELETE CASCADE,
 service_id TEXT NOT NULL REFERENCES services(id) ON DELETE CASCADE,
 secret_cipher BYTEA NOT NULL,
 secret_nonce BYTEA NOT NULL,
 created_by TEXT NOT NULL,
 created_at BIGINT NOT NULL
);
CREATE INDEX waf_gateway_keys_scope ON waf_gateway_keys(org_id, project_id, created_at DESC);
