-- Preserve existing executions and logs while extending the state machine.
CREATE TABLE cron_runs_recovery (
    id             TEXT PRIMARY KEY,
    org_id         TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    project_id     TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    job_id         TEXT NOT NULL REFERENCES cron_jobs(id) ON DELETE CASCADE,
    service_id     TEXT NOT NULL,
    environment_id TEXT NOT NULL REFERENCES environments(id) ON DELETE CASCADE,
    job_name       TEXT NOT NULL,
    trigger        TEXT NOT NULL CHECK (trigger IN ('schedule', 'catchup', 'manual')),
    status         TEXT NOT NULL CHECK (status IN ('queued', 'running', 'recovering', 'result_unknown', 'succeeded', 'failed', 'timed_out', 'cancelled', 'skipped')),
    scheduled_at   INTEGER NOT NULL DEFAULT 0,
    started_at     INTEGER NOT NULL DEFAULT 0,
    finished_at    INTEGER NOT NULL DEFAULT 0,
    exit_code      INTEGER,
    http_status    INTEGER,
    error          TEXT NOT NULL DEFAULT '',
    node_id        TEXT NOT NULL DEFAULT '',
    triggered_by   TEXT NOT NULL DEFAULT '',
    logs_pruned    INTEGER NOT NULL DEFAULT 0,
    created_at     INTEGER NOT NULL,
    execution_kind TEXT NOT NULL DEFAULT '' CHECK (execution_kind IN ('', 'command', 'http')),
    deployment_id TEXT NOT NULL DEFAULT '',
    timeout_seconds INTEGER NOT NULL DEFAULT 0,
    cancel_requested INTEGER NOT NULL DEFAULT 0
);
INSERT INTO cron_runs_recovery (id, org_id, project_id, job_id, service_id, environment_id, job_name, trigger, status, scheduled_at, started_at, finished_at, exit_code, http_status, error, node_id, triggered_by, logs_pruned, created_at) SELECT id, org_id, project_id, job_id, service_id, environment_id, job_name, trigger, status, scheduled_at, started_at, finished_at, exit_code, http_status, error, node_id, triggered_by, logs_pruned, created_at FROM cron_runs;
CREATE TEMP TABLE cron_recovery_logs AS SELECT run_id, org_id, log FROM cron_run_logs;
DROP TABLE cron_run_logs;
DROP TABLE cron_runs;
ALTER TABLE cron_runs_recovery RENAME TO cron_runs;
CREATE INDEX cron_runs_job ON cron_runs(org_id, job_id, environment_id, created_at);
CREATE INDEX cron_runs_unfinished ON cron_runs(status) WHERE status IN ('queued', 'running', 'recovering');
CREATE TABLE cron_run_logs (
    run_id TEXT PRIMARY KEY REFERENCES cron_runs(id) ON DELETE CASCADE,
    org_id TEXT NOT NULL,
    log BLOB NOT NULL
);
INSERT INTO cron_run_logs SELECT run_id, org_id, log FROM cron_recovery_logs;
DROP TABLE cron_recovery_logs;
