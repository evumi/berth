CREATE TABLE project_waf (
 project_id TEXT PRIMARY KEY REFERENCES projects(id) ON DELETE CASCADE,
 org_id TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
 settings BLOB NOT NULL
);
CREATE INDEX project_waf_org ON project_waf(org_id, project_id);
CREATE TABLE waf_events (
 id TEXT PRIMARY KEY,
 org_id TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
 project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
 environment_id TEXT NOT NULL REFERENCES environments(id) ON DELETE CASCADE,
 service_id TEXT NOT NULL REFERENCES services(id) ON DELETE CASCADE,
 at INTEGER NOT NULL,
 action TEXT NOT NULL,
 request_id TEXT NOT NULL,
 event BLOB NOT NULL
);
CREATE INDEX waf_events_scope ON waf_events(org_id, project_id, id DESC);
CREATE INDEX waf_events_retention ON waf_events(org_id, at);
