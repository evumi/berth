-- Rebuild the capability check without changing existing enabled capabilities.
CREATE TABLE project_capabilities_new (
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    org_id TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    name TEXT NOT NULL CHECK (name IN ('cron','kv','queues','alarms','storage')),
    enabled_at INTEGER NOT NULL,
    enabled_by TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (project_id, name)
);
INSERT INTO project_capabilities_new SELECT * FROM project_capabilities;
DROP TABLE project_capabilities;
ALTER TABLE project_capabilities_new RENAME TO project_capabilities;
CREATE INDEX project_capabilities_org ON project_capabilities(org_id, project_id);

CREATE TABLE project_object_storage (
    project_id TEXT PRIMARY KEY REFERENCES projects(id) ON DELETE CASCADE,
    org_id TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    data BLOB NOT NULL,
    updated_at INTEGER NOT NULL
);
CREATE INDEX project_object_storage_org ON project_object_storage(org_id, project_id);
ALTER TABLE domains ADD COLUMN storage_bucket TEXT NOT NULL DEFAULT '';

ALTER TABLE domains ADD COLUMN storage_endpoint INTEGER NOT NULL DEFAULT 0;
