CREATE TABLE analytics_providers (
 id TEXT PRIMARY KEY,
 org_id TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
 kind TEXT NOT NULL,
 app_url TEXT NOT NULL,
 instance_id TEXT NOT NULL,
 name TEXT NOT NULL DEFAULT '',
 project_id TEXT NOT NULL DEFAULT '',
 service_id TEXT NOT NULL DEFAULT '',
 client_id TEXT NOT NULL DEFAULT '',
 client_auth TEXT NOT NULL DEFAULT '',
 client_secret_ct BLOB,
 client_secret_nonce BLOB,
 metadata_json TEXT NOT NULL DEFAULT '',
 status TEXT NOT NULL,
 enrolled_at INTEGER NOT NULL DEFAULT 0,
 last_seen_at INTEGER NOT NULL DEFAULT 0,
 UNIQUE (org_id, instance_id),
 UNIQUE (org_id, app_url)
);
CREATE TABLE analytics_connections (
 id TEXT PRIMARY KEY,
 org_id TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
 provider_id TEXT NOT NULL REFERENCES analytics_providers(id) ON DELETE CASCADE,
 grant_id TEXT NOT NULL,
 team_id TEXT NOT NULL DEFAULT '',
 team_name TEXT NOT NULL DEFAULT '',
 scopes TEXT NOT NULL DEFAULT '',
 site_cache_json TEXT NOT NULL DEFAULT '',
 refresh_ct BLOB,
 refresh_nonce BLOB,
 access_ct BLOB,
 access_nonce BLOB,
 access_expires_at INTEGER NOT NULL DEFAULT 0,
 status TEXT NOT NULL,
 problem_code TEXT NOT NULL DEFAULT '',
 granted_by TEXT NOT NULL DEFAULT '',
 created_at INTEGER NOT NULL DEFAULT 0,
 refreshed_at INTEGER NOT NULL DEFAULT 0,
 UNIQUE (org_id, provider_id, grant_id)
);
CREATE TABLE analytics_bindings (
 id TEXT PRIMARY KEY,
 org_id TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
 service_id TEXT NOT NULL REFERENCES services(id) ON DELETE CASCADE,
 environment_id TEXT NOT NULL REFERENCES environments(id) ON DELETE CASCADE,
 connection_id TEXT NOT NULL DEFAULT '',
 site_id TEXT NOT NULL DEFAULT '',
 site_domain TEXT NOT NULL DEFAULT '',
 collection_mode TEXT NOT NULL DEFAULT 'off',
 collection_state TEXT NOT NULL DEFAULT '',
 collection_problem TEXT NOT NULL DEFAULT '',
 created_by TEXT NOT NULL DEFAULT '',
 updated_at INTEGER NOT NULL DEFAULT 0,
 UNIQUE (org_id, service_id, environment_id)
);
CREATE INDEX analytics_bindings_connection ON analytics_bindings(org_id, connection_id);
CREATE TABLE analytics_discoveries (
 org_id TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
 service_id TEXT NOT NULL REFERENCES services(id) ON DELETE CASCADE,
 environment_id TEXT NOT NULL REFERENCES environments(id) ON DELETE CASCADE,
 candidates_json TEXT NOT NULL DEFAULT '[]',
 checked_at INTEGER NOT NULL DEFAULT 0,
 problem_code TEXT NOT NULL DEFAULT '',
 PRIMARY KEY (org_id, service_id, environment_id)
);
CREATE TABLE analytics_auth_tx (
 state_hash BLOB PRIMARY KEY,
 org_id TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
 user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
 service_id TEXT NOT NULL,
 environment_id TEXT NOT NULL,
 provider_id TEXT NOT NULL,
 pkce_ct BLOB NOT NULL,
 pkce_nonce BLOB NOT NULL,
 scopes TEXT NOT NULL DEFAULT '',
 data_domain TEXT NOT NULL DEFAULT '',
 return_to TEXT NOT NULL DEFAULT '',
 expires_at INTEGER NOT NULL,
 consumed_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX analytics_auth_tx_expires ON analytics_auth_tx(expires_at);
ALTER TABLE services ADD COLUMN integration TEXT NOT NULL DEFAULT '';
