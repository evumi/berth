CREATE TABLE worker_projects (
  project_id TEXT PRIMARY KEY REFERENCES projects(id) ON DELETE CASCADE,
  org_id TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
  service_id TEXT NOT NULL UNIQUE REFERENCES services(id) ON DELETE CASCADE,
  current_revision TEXT NOT NULL
);
CREATE TABLE worker_versions (
  project_id TEXT NOT NULL REFERENCES worker_projects(project_id) ON DELETE CASCADE,
  org_id TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
  revision TEXT NOT NULL,
  document BLOB NOT NULL,
  lockfile TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  PRIMARY KEY(project_id, revision)
);
CREATE INDEX worker_versions_org ON worker_versions(org_id, project_id, created_at);
