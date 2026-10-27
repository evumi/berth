CREATE TABLE project_https (
 project_id TEXT PRIMARY KEY REFERENCES projects(id) ON DELETE CASCADE,
 org_id TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
 version INTEGER NOT NULL,
 data TEXT NOT NULL
);
CREATE INDEX project_https_org ON project_https(org_id);
ALTER TABLE certificates ADD COLUMN org_id TEXT NOT NULL DEFAULT '';
ALTER TABLE certificates ADD COLUMN project_id TEXT NOT NULL DEFAULT '';
