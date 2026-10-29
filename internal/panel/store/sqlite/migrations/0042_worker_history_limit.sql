-- Retain five recent source/lock snapshots plus revisions still in use.
-- Deleted SQLite pages are reusable; no blocking VACUUM is run during startup.
DELETE FROM worker_versions
 WHERE rowid NOT IN (
 SELECT rowid FROM (
 SELECT rowid,row_number() OVER (PARTITION BY org_id,project_id ORDER BY created_at DESC,rowid DESC) AS position
 FROM worker_versions) WHERE position <= 5)
 AND NOT EXISTS (SELECT 1 FROM worker_projects p WHERE p.org_id=worker_versions.org_id AND p.project_id=worker_versions.project_id AND p.current_revision=worker_versions.revision)
 AND NOT EXISTS (SELECT 1 FROM deployments d JOIN worker_projects p ON p.org_id=d.org_id AND p.service_id=d.service_id
 WHERE p.org_id=worker_versions.org_id AND p.project_id=worker_versions.project_id AND d.commit_sha=worker_versions.revision
 AND d.status NOT IN ('failed','rolled_back','superseded','cancelled'));
