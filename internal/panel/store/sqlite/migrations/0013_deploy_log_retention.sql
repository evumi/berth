-- Build logs and deploy events are pruned by retention (newest N per service and environment,
-- within D days); the deployment row stays for history and rollback and remembers it here.
ALTER TABLE deployments ADD COLUMN logs_pruned INTEGER NOT NULL DEFAULT 0;
