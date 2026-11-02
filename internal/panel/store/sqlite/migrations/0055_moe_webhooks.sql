CREATE TABLE script_webhooks (
 id TEXT PRIMARY KEY,
 org_id TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
 project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
 service_id TEXT NOT NULL REFERENCES services(id) ON DELETE CASCADE,
 environment_id TEXT NOT NULL REFERENCES environments(id) ON DELETE CASCADE,
 secret_cipher BLOB NOT NULL,
 secret_nonce BLOB NOT NULL,
 created_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX script_webhooks_scope ON script_webhooks(org_id,id);
CREATE INDEX script_webhooks_project ON script_webhooks(org_id,project_id);
CREATE TABLE script_deliveries (
 org_id TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
 webhook_id TEXT NOT NULL REFERENCES script_webhooks(id) ON DELETE CASCADE,
 digest TEXT NOT NULL,
 at INTEGER NOT NULL,
 done INTEGER NOT NULL DEFAULT 0,
 PRIMARY KEY(org_id,webhook_id,digest)
);
