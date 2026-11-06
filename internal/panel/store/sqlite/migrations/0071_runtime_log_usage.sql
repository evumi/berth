-- Runtime log history no longer cascades from services and environments: deleting one inside a
-- user's request would delete up to a service's whole budget in that transaction. The
-- retention sweep removes such lines in small chunks instead. Org deletion still cascades.
-- `system` marks lines the panel wrote (dropped-lines notices).
CREATE TABLE runtime_logs_v2 (
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 org_id TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
 service_id TEXT NOT NULL,
 environment_id TEXT NOT NULL,
 deployment_id TEXT NOT NULL,
 instance_id TEXT NOT NULL,
 node_id TEXT NOT NULL,
 at INTEGER NOT NULL,
 received_at INTEGER NOT NULL,
 stderr INTEGER NOT NULL,
 line TEXT NOT NULL,
 size_bytes INTEGER NOT NULL,
 system INTEGER NOT NULL DEFAULT 0
);
INSERT INTO runtime_logs_v2(id, org_id, service_id, environment_id, deployment_id, instance_id, node_id, at, received_at,
 stderr, line, size_bytes)
 SELECT id, org_id, service_id, environment_id, deployment_id, instance_id, node_id, at, received_at, stderr, line, size_bytes
 FROM runtime_logs;
DROP TABLE runtime_logs;
ALTER TABLE runtime_logs_v2 RENAME TO runtime_logs;
CREATE INDEX runtime_logs_search ON runtime_logs(org_id, service_id, environment_id, at DESC, id DESC);
CREATE INDEX runtime_logs_expiry ON runtime_logs(received_at);
CREATE INDEX runtime_logs_service ON runtime_logs(service_id, id, size_bytes);
CREATE INDEX runtime_logs_org ON runtime_logs(org_id, id, size_bytes);

-- Running byte totals per service and environment, kept by appends and deletes, so the sweep
-- finds services and orgs over budget (and lines of deleted services) without aggregating
-- the log table.
CREATE TABLE runtime_log_usage (
 org_id TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
 service_id TEXT NOT NULL,
 environment_id TEXT NOT NULL,
 bytes INTEGER NOT NULL,
 PRIMARY KEY (org_id, service_id, environment_id)
);
INSERT INTO runtime_log_usage(org_id, service_id, environment_id, bytes)
 SELECT org_id, service_id, environment_id, SUM(size_bytes) FROM runtime_logs GROUP BY org_id, service_id, environment_id;
