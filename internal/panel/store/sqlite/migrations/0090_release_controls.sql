-- core.ReleasePolicy as JSON: one per project, and one org default (project_id '').
CREATE TABLE release_policies (
 org_id TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
 project_id TEXT NOT NULL DEFAULT '',
 policy TEXT NOT NULL,
 updated_by TEXT NOT NULL DEFAULT '',
 updated_at INTEGER NOT NULL,
 PRIMARY KEY (org_id, project_id)
);
CREATE TRIGGER release_policy_project_cleanup AFTER DELETE ON projects BEGIN
 DELETE FROM release_policies WHERE org_id=OLD.org_id AND project_id=OLD.id;
END;
-- A queued release held for approval has awaiting_since set; the queue skips it.
ALTER TABLE deployments ADD COLUMN awaiting_since INTEGER NOT NULL DEFAULT 0;
-- The reason an owner gave to release past a freeze or the required approvals.
ALTER TABLE deployments ADD COLUMN override_reason TEXT NOT NULL DEFAULT '';
CREATE INDEX deployments_awaiting ON deployments(org_id) WHERE awaiting_since <> 0 AND status = 'queued';
CREATE TABLE deployment_approvals (
 org_id TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
 deployment_id TEXT NOT NULL REFERENCES deployments(id) ON DELETE CASCADE,
 user_id TEXT NOT NULL,
 decision TEXT NOT NULL,
 comment TEXT NOT NULL DEFAULT '',
 at INTEGER NOT NULL,
 PRIMARY KEY (deployment_id, user_id)
);
