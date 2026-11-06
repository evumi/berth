-- Runtime log history (ARCHITECTURE §7): already-redacted container output collected by the
-- panel, bounded by age (received_at) and per-service/per-org byte budgets.
CREATE TABLE runtime_logs (
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 org_id TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
 service_id TEXT NOT NULL REFERENCES services(id) ON DELETE CASCADE,
 environment_id TEXT NOT NULL REFERENCES environments(id) ON DELETE CASCADE,
 deployment_id TEXT NOT NULL,
 instance_id TEXT NOT NULL,
 node_id TEXT NOT NULL,
 at INTEGER NOT NULL,
 received_at INTEGER NOT NULL,
 stderr INTEGER NOT NULL,
 line TEXT NOT NULL,
 size_bytes INTEGER NOT NULL
);
CREATE INDEX runtime_logs_search ON runtime_logs(org_id, service_id, environment_id, at DESC, id DESC);
CREATE INDEX runtime_logs_expiry ON runtime_logs(received_at);
-- Covering indexes: the byte-budget sweep sums size_bytes without touching the table.
CREATE INDEX runtime_logs_service ON runtime_logs(service_id, id, size_bytes);
CREATE INDEX runtime_logs_org ON runtime_logs(org_id, id, size_bytes);
-- Collection checkpoints survive log expiry so a restarted collector does not reinsert lines.
CREATE TABLE runtime_log_cursors (
 instance_id TEXT PRIMARY KEY,
 org_id TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
 at INTEGER NOT NULL,
 updated_at INTEGER NOT NULL
);

-- OTLP log drains. headers is a sealed JSON object (secrets.Box, purpose log-drain-headers);
-- header_meta holds only names and last4.
CREATE TABLE log_drains (
 id TEXT PRIMARY KEY,
 org_id TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
 name TEXT NOT NULL,
 protocol TEXT NOT NULL,
 endpoint TEXT NOT NULL,
 header_meta TEXT NOT NULL DEFAULT '[]',
 headers BLOB,
 headers_nonce BLOB,
 project_ids TEXT NOT NULL DEFAULT '[]',
 include_build_logs INTEGER NOT NULL DEFAULT 0,
 enabled INTEGER NOT NULL DEFAULT 1,
 created_by TEXT NOT NULL DEFAULT '',
 created_at INTEGER NOT NULL,
 updated_at INTEGER NOT NULL,
 last_success_at INTEGER NOT NULL DEFAULT 0,
 last_error_at INTEGER NOT NULL DEFAULT 0,
 last_error_class TEXT NOT NULL DEFAULT '',
 UNIQUE (org_id, name)
);
