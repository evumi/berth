-- Attack detection episodes; one that reached "ban" is the ban. blocked and released_at are the
-- truth for those two fields: readers lay them over the JSON, so a late report cannot undo them.
CREATE TABLE waf_detections (
 id TEXT PRIMARY KEY,
 org_id TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
 project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
 environment_id TEXT NOT NULL REFERENCES environments(id) ON DELETE CASCADE,
 service_id TEXT NOT NULL REFERENCES services(id) ON DELETE CASCADE,
 scope_id TEXT NOT NULL,
 client TEXT NOT NULL,
 level TEXT NOT NULL,
 shadow INTEGER NOT NULL,
 started_at INTEGER NOT NULL,
 updated_at INTEGER NOT NULL,
 expires_at INTEGER,
 released_at INTEGER,
 blocked INTEGER NOT NULL DEFAULT 0,
 detection BLOB NOT NULL
);
CREATE INDEX waf_detections_scope ON waf_detections(org_id, project_id, id DESC);
CREATE INDEX waf_detections_bans ON waf_detections(org_id, expires_at);
CREATE INDEX waf_detections_client ON waf_detections(org_id, scope_id, client, started_at);
CREATE INDEX waf_detections_retention ON waf_detections(org_id, updated_at);
