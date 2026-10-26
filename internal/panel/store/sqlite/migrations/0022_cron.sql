-- Cron (ARCHITECTURE "Cron"): job definitions, runs and their logs, the scheduler's cursor per
-- (job, environment), the berth.json / vercel.json a deployment declared, and the platform
-- secrets (BERTH_SIGNING_SECRET, CRON_SECRET) of an environment.

-- A job of one service. environment_id NULL: defined in the UI/API (applies to production and,
-- with previews, to every preview); else declared by the live deployment of that environment
-- (source berth.json or vercel.json), replaced when another deployment goes live there.
CREATE TABLE cron_jobs (
    id              TEXT PRIMARY KEY,
    org_id          TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    project_id      TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    service_id      TEXT NOT NULL REFERENCES services(id) ON DELETE CASCADE,
    environment_id  TEXT REFERENCES environments(id) ON DELETE CASCADE,
    source          TEXT NOT NULL CHECK (source IN ('ui', 'berth.json', 'vercel.json')),
    name            TEXT NOT NULL,
    schedule        TEXT NOT NULL,
    kind            TEXT NOT NULL CHECK (kind IN ('command', 'http')),
    command         TEXT NOT NULL DEFAULT '[]', -- JSON argv
    path            TEXT NOT NULL DEFAULT '',
    method          TEXT NOT NULL DEFAULT '',
    timeout_seconds INTEGER NOT NULL,
    previews        INTEGER NOT NULL DEFAULT 0,
    vercel_auth     INTEGER NOT NULL DEFAULT 0,
    enabled         INTEGER NOT NULL DEFAULT 1,
    created_by      TEXT NOT NULL DEFAULT '',
    created_at      INTEGER NOT NULL,
    updated_at      INTEGER NOT NULL
);
CREATE UNIQUE INDEX cron_jobs_name ON cron_jobs(service_id, ifnull(environment_id, ''), name);
CREATE INDEX cron_jobs_org ON cron_jobs(org_id, project_id);

CREATE TABLE cron_runs (
    id             TEXT PRIMARY KEY,
    org_id         TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    project_id     TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    job_id         TEXT NOT NULL REFERENCES cron_jobs(id) ON DELETE CASCADE,
    service_id     TEXT NOT NULL,
    environment_id TEXT NOT NULL REFERENCES environments(id) ON DELETE CASCADE,
    job_name       TEXT NOT NULL,
    trigger        TEXT NOT NULL CHECK (trigger IN ('schedule', 'catchup', 'manual')),
    status         TEXT NOT NULL CHECK (status IN ('queued', 'running', 'succeeded', 'failed', 'timed_out', 'cancelled', 'skipped')),
    scheduled_at   INTEGER NOT NULL DEFAULT 0,
    started_at     INTEGER NOT NULL DEFAULT 0,
    finished_at    INTEGER NOT NULL DEFAULT 0,
    exit_code      INTEGER,
    http_status    INTEGER,
    error          TEXT NOT NULL DEFAULT '',
    node_id        TEXT NOT NULL DEFAULT '',
    triggered_by   TEXT NOT NULL DEFAULT '',
    logs_pruned    INTEGER NOT NULL DEFAULT 0,
    created_at     INTEGER NOT NULL
);
CREATE INDEX cron_runs_job ON cron_runs(org_id, job_id, environment_id, created_at);
CREATE INDEX cron_runs_unfinished ON cron_runs(status) WHERE status IN ('queued', 'running');

CREATE TABLE cron_run_logs (
    run_id TEXT PRIMARY KEY REFERENCES cron_runs(id) ON DELETE CASCADE,
    org_id TEXT NOT NULL,
    log    BLOB NOT NULL
);

-- The last schedule slot handled for a job in an environment (fired, skipped, or passed while
-- the job could not run there), so a restart runs a missed slot once and never twice.
CREATE TABLE cron_cursors (
    job_id         TEXT NOT NULL REFERENCES cron_jobs(id) ON DELETE CASCADE,
    environment_id TEXT NOT NULL REFERENCES environments(id) ON DELETE CASCADE,
    org_id         TEXT NOT NULL,
    last_slot      INTEGER NOT NULL,
    PRIMARY KEY (job_id, environment_id)
);

-- What a deployment's build declared (berthjson.Config as JSON). No row: the deployment
-- declared nothing (image sources, older agents) and leaves the file jobs as they are.
CREATE TABLE deployment_job_configs (
    deployment_id TEXT PRIMARY KEY REFERENCES deployments(id) ON DELETE CASCADE,
    org_id        TEXT NOT NULL,
    config        TEXT NOT NULL
);

-- Platform secrets of an environment, sealed with the org DEK (purpose platform-secret, id
-- <environment>/<name>).
CREATE TABLE env_platform_secrets (
    environment_id TEXT NOT NULL REFERENCES environments(id) ON DELETE CASCADE,
    name           TEXT NOT NULL CHECK (name IN ('BERTH_SIGNING_SECRET', 'CRON_SECRET')),
    org_id         TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    project_id     TEXT NOT NULL,
    secret_cipher  BLOB NOT NULL,
    secret_nonce   BLOB NOT NULL,
    created_at     INTEGER NOT NULL,
    PRIMARY KEY (environment_id, name)
);
CREATE INDEX env_platform_secrets_org ON env_platform_secrets(org_id, environment_id);

-- The cleanup queue learns a kind: 'job', the RunJob container of run instance_id.
CREATE TABLE removals_new (
    id             TEXT PRIMARY KEY,
    org_id         TEXT NOT NULL,
    node_id        TEXT NOT NULL,
    kind           TEXT NOT NULL CHECK (kind IN ('container', 'instance', 'volumes', 'network', 'job')),
    container_id   TEXT NOT NULL DEFAULT '',
    instance_id    TEXT NOT NULL DEFAULT '',
    service_id     TEXT NOT NULL DEFAULT '',
    environment_id TEXT NOT NULL DEFAULT '',
    to_state       TEXT NOT NULL DEFAULT '',
    attempts       INTEGER NOT NULL DEFAULT 0,
    last_error     TEXT NOT NULL DEFAULT '',
    created_at     INTEGER NOT NULL
);
INSERT INTO removals_new SELECT id, org_id, node_id, kind, container_id, instance_id, service_id, environment_id, to_state, attempts, last_error, created_at FROM removals;
DROP TABLE removals;
ALTER TABLE removals_new RENAME TO removals;
CREATE INDEX removals_node ON removals(node_id, created_at);
