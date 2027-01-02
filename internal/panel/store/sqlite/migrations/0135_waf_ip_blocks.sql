-- Addresses people decided to keep out. org_id NULL: a platform administrator's block.
CREATE TABLE waf_ip_blocks (
 id TEXT PRIMARY KEY,
 org_id TEXT REFERENCES orgs(id) ON DELETE CASCADE,
 project_id TEXT REFERENCES projects(id) ON DELETE CASCADE,
 environment_id TEXT REFERENCES environments(id) ON DELETE CASCADE,
 scope TEXT NOT NULL,
 scope_id TEXT NOT NULL,
 address TEXT NOT NULL,
 reason TEXT NOT NULL,
 created_by TEXT NOT NULL,
 created_at INTEGER NOT NULL,
 expires_at INTEGER,
 removed_at INTEGER,
 removed_by TEXT NOT NULL DEFAULT '',
 blocked INTEGER NOT NULL DEFAULT 0,
 last_hit_at INTEGER
);
CREATE INDEX waf_ip_blocks_scope ON waf_ip_blocks(org_id, id DESC);
CREATE INDEX waf_ip_blocks_address ON waf_ip_blocks(scope_id, address);
