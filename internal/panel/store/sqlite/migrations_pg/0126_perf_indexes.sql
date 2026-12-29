-- Performance indexes for hot queries, retention sweeps, and active-deployment recovery.
CREATE INDEX IF NOT EXISTS deployments_active
    ON deployments(status, created_at)
    WHERE status IN ('dispatching', 'waiting_runner', 'building', 'artifact_ready', 'staging', 'starting', 'healthy', 'switching');

CREATE INDEX IF NOT EXISTS deployments_svc_created
    ON deployments(org_id, service_id, created_at DESC);

CREATE INDEX IF NOT EXISTS deployments_unpruned
    ON deployments(org_id, service_id, environment_id, created_at DESC)
    WHERE logs_pruned = 0;

CREATE INDEX IF NOT EXISTS sessions_expires
    ON sessions(expires_at);
