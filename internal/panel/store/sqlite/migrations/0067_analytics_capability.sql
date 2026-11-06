-- Analytics becomes an opt-in project capability (ARCHITECTURE "Service analytics").

CREATE TABLE project_capabilities_new (
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    org_id TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    name TEXT NOT NULL CHECK (name IN ('cron','kv','queues','alarms','storage','analytics')),
    enabled_at INTEGER NOT NULL,
    enabled_by TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (project_id, name)
);
INSERT INTO project_capabilities_new SELECT * FROM project_capabilities;
DROP TABLE project_capabilities;
ALTER TABLE project_capabilities_new RENAME TO project_capabilities;
CREATE INDEX project_capabilities_org ON project_capabilities(org_id, project_id);

-- Projects that already have a bound site keep their analytics: the capability is on for them.
-- enabled_at uses the store's unit (Unix nanoseconds).
INSERT OR IGNORE INTO project_capabilities(project_id, org_id, name, enabled_at, enabled_by)
SELECT DISTINCT s.project_id, s.org_id, 'analytics', CAST(strftime('%s','now') AS INTEGER) * 1000000000, 'migration'
FROM analytics_bindings b
JOIN services s ON s.org_id = b.org_id AND s.id = b.service_id
WHERE b.site_id != '';

-- A binding with no site and collection off is a leftover of discovery; it carries nothing.
DELETE FROM analytics_bindings WHERE site_id = '' AND collection_mode = 'off';
