-- Durable preview resource hosts are separate from deployable preview environments.
-- Existing namespaces, buckets, credentials and volumes are deliberately untouched.
ALTER TABLE environments ADD COLUMN capability_scope INTEGER NOT NULL DEFAULT 0;
CREATE UNIQUE INDEX environments_capability_preview ON environments(project_id)
    WHERE capability_scope = 1;

ALTER TABLE queues ADD COLUMN bindings TEXT NOT NULL DEFAULT '[]';

DROP INDEX cron_jobs_name;
CREATE UNIQUE INDEX cron_jobs_name ON cron_jobs(service_id,ifnull(environment_id,''),name,source='ui');

-- Preserve UI schedules as two independent definitions. Old per-PR file definitions and
-- execution history remain retained; newly deployed declarations write to the stable scope.
INSERT INTO environments(id,org_id,project_id,kind,name,status,created_at,capability_scope)
 SELECT 'env_resources_'||id,org_id,id,'preview','env_resources_'||id,'active',created_at,1 FROM projects;
INSERT INTO cron_jobs(id,org_id,project_id,service_id,environment_id,source,name,schedule,kind,command,path,method,timeout_seconds,previews,vercel_auth,enabled,created_by,created_at,updated_at)
 SELECT id||'_preview',org_id,project_id,service_id,'env_resources_'||project_id,source,name,schedule,kind,command,path,method,timeout_seconds,1,vercel_auth,enabled,created_by,created_at,updated_at
 FROM cron_jobs WHERE environment_id IS NULL AND previews=1;
UPDATE cron_jobs SET environment_id=(SELECT id FROM environments e WHERE e.project_id=cron_jobs.project_id AND e.kind='production'),previews=0
 WHERE environment_id IS NULL;

-- Creator ownership is not a deletion dependency for project D2. Workers remain locked by type.
UPDATE services SET owner_service_id='' WHERE platform='d2';
UPDATE queues SET bindings=json_array(consumer_service_id) WHERE consumer_service_id IS NOT NULL;

-- Existing D2 projects need an actual database in the new scope. The orchestrator creates
-- its credentials and empty volume normally; production and retained per-PR volumes stay put.
INSERT INTO deployments(id,org_id,project_id,service_id,environment_id,status,trigger,created_at)
 SELECT 'dep_resources_'||s.id,s.org_id,s.project_id,s.id,'env_resources_'||s.project_id,
 'queued','manual',CAST(strftime('%s','now') AS INTEGER)*1000000000
 FROM services s JOIN projects p ON p.id=s.project_id AND p.org_id=s.org_id
 WHERE s.platform='d2' AND s.deleting_at=0 AND p.deleting_at=0;
