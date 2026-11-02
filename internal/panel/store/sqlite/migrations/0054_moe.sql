CREATE TABLE script_versions (
 id TEXT PRIMARY KEY,
 org_id TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
 project_id TEXT NOT NULL,
 version BLOB NOT NULL
);
CREATE INDEX script_versions_scope ON script_versions(org_id,project_id,id);
CREATE TABLE script_bindings (
 org_id TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
 project_id TEXT NOT NULL,
 kind TEXT NOT NULL,
 version_id TEXT NOT NULL,
 fail_closed INTEGER NOT NULL,
 revision INTEGER NOT NULL,
 PRIMARY KEY(org_id,project_id,kind)
);
CREATE TABLE script_decisions (
 org_id TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
 deployment_id TEXT NOT NULL REFERENCES deployments(id) ON DELETE CASCADE,
 decision BLOB NOT NULL,
 PRIMARY KEY(org_id,deployment_id)
);

-- Empty project scope is reserved for organization notification templates.
CREATE TRIGGER script_project_cleanup AFTER DELETE ON projects BEGIN
 DELETE FROM script_bindings WHERE org_id=OLD.org_id AND project_id=OLD.id;
 DELETE FROM script_versions WHERE org_id=OLD.org_id AND project_id=OLD.id;
END;
