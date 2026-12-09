-- Unified cloud compute lifecycle (providers, pools, instances, leases)
-- and GitHub Actions runner profiles & jobs (cost-first free/static + elastic VM).

ALTER TABLE nodes ADD COLUMN runner INTEGER NOT NULL DEFAULT 0;
ALTER TABLE nodes ADD COLUMN dedicated_ci INTEGER NOT NULL DEFAULT 0;
ALTER TABLE nodes ADD COLUMN ephemeral INTEGER NOT NULL DEFAULT 0;
ALTER TABLE nodes ADD COLUMN machine_id TEXT NOT NULL DEFAULT '';
ALTER TABLE nodes ADD COLUMN cost_tier INTEGER NOT NULL DEFAULT 0;

ALTER TABLE join_tokens ADD COLUMN machine_id TEXT NOT NULL DEFAULT '';
ALTER TABLE join_tokens ADD COLUMN ephemeral INTEGER NOT NULL DEFAULT 0;
ALTER TABLE join_tokens ADD COLUMN worker INTEGER NOT NULL DEFAULT 1;
ALTER TABLE join_tokens ADD COLUMN builder INTEGER NOT NULL DEFAULT 0;
ALTER TABLE join_tokens ADD COLUMN runner INTEGER NOT NULL DEFAULT 0;
ALTER TABLE join_tokens ADD COLUMN dedicated_ci INTEGER NOT NULL DEFAULT 0;
ALTER TABLE join_tokens ADD COLUMN region TEXT NOT NULL DEFAULT '';
ALTER TABLE join_tokens ADD COLUMN cost_tier INTEGER NOT NULL DEFAULT 0;

CREATE TABLE cloud_providers (
    id                     TEXT PRIMARY KEY,
    name                   TEXT NOT NULL UNIQUE,
    kind                   TEXT NOT NULL,
    config_json            TEXT NOT NULL DEFAULT '{}',
    credentials_ciphertext BLOB NOT NULL,
    credentials_nonce      BLOB NOT NULL,
    credentials_last4      TEXT NOT NULL DEFAULT '',
    max_instances          INTEGER NOT NULL DEFAULT 10,
    max_creates_per_hour   INTEGER NOT NULL DEFAULT 30,
    enabled                INTEGER NOT NULL DEFAULT 1,
    last_validated_at      INTEGER NOT NULL DEFAULT 0,
    last_error             TEXT NOT NULL DEFAULT '',
    created_at             INTEGER NOT NULL,
    updated_at             INTEGER NOT NULL
);

CREATE TABLE machine_pools (
    id                   TEXT PRIMARY KEY,
    name                 TEXT NOT NULL UNIQUE,
    provider_id          TEXT NOT NULL REFERENCES cloud_providers(id) ON DELETE RESTRICT,
    bootstrap_mode       TEXT NOT NULL,
    roles_json           TEXT NOT NULL DEFAULT '{}',
    region               TEXT NOT NULL DEFAULT '',
    arch                 TEXT NOT NULL DEFAULT 'amd64',
    instance_type        TEXT NOT NULL,
    image_ref            TEXT NOT NULL DEFAULT '',
    spot                 INTEGER NOT NULL DEFAULT 0,
    billing_unit         TEXT NOT NULL DEFAULT 'second',
    cost_tier            INTEGER NOT NULL DEFAULT 10,
    hourly_cost_cents    INTEGER NOT NULL DEFAULT 0,
    min_instances        INTEGER NOT NULL DEFAULT 0,
    max_instances        INTEGER NOT NULL DEFAULT 5,
    idle_ttl_seconds     INTEGER NOT NULL DEFAULT 300,
    max_lifetime_seconds INTEGER NOT NULL DEFAULT 21600,
    boot_timeout_seconds INTEGER NOT NULL DEFAULT 360,
    reuse_policy         TEXT NOT NULL DEFAULT 'ephemeral_vm',
    provider_config_json TEXT NOT NULL DEFAULT '{}',
    enabled              INTEGER NOT NULL DEFAULT 1,
    created_at           INTEGER NOT NULL,
    updated_at           INTEGER NOT NULL
);
CREATE INDEX machine_pools_provider ON machine_pools(provider_id);

CREATE TABLE machine_instances (
    id                   TEXT PRIMARY KEY,
    pool_id              TEXT NOT NULL,
    provider_id          TEXT NOT NULL,
    provider_instance_id TEXT NOT NULL DEFAULT '',
    node_id              TEXT NOT NULL DEFAULT '',
    name                 TEXT NOT NULL,
    region               TEXT NOT NULL DEFAULT '',
    arch                 TEXT NOT NULL DEFAULT 'amd64',
    public_ip            TEXT NOT NULL DEFAULT '',
    state                TEXT NOT NULL,
    bootstrap_mode       TEXT NOT NULL,
    reuse_policy         TEXT NOT NULL DEFAULT 'ephemeral_vm',
    bound_org_id         TEXT NOT NULL DEFAULT '',
    bootstrap_token_hash BLOB,
    bootstrap_expires_at INTEGER NOT NULL DEFAULT 0,
    bootstrap_used_at    INTEGER NOT NULL DEFAULT 0,
    runner_token_hash    BLOB,
    hourly_cost_cents    INTEGER NOT NULL DEFAULT 0,
    jobs_completed       INTEGER NOT NULL DEFAULT 0,
    created_at           INTEGER NOT NULL,
    ready_at             INTEGER NOT NULL DEFAULT 0,
    last_active_at       INTEGER NOT NULL DEFAULT 0,
    expires_at           INTEGER NOT NULL DEFAULT 0,
    deleted_at           INTEGER NOT NULL DEFAULT 0,
    last_error           TEXT NOT NULL DEFAULT ''
);
CREATE INDEX machine_instances_pool_state ON machine_instances(pool_id, state);
CREATE INDEX machine_instances_provider_state ON machine_instances(provider_id, state);
CREATE INDEX machine_instances_node ON machine_instances(node_id);
CREATE INDEX machine_instances_bootstrap_hash ON machine_instances(bootstrap_token_hash);
CREATE INDEX machine_instances_runner_hash ON machine_instances(runner_token_hash);

CREATE TABLE machine_leases (
    id           TEXT PRIMARY KEY,
    machine_id   TEXT NOT NULL DEFAULT '',
    node_id      TEXT NOT NULL DEFAULT '',
    pool_id      TEXT NOT NULL DEFAULT '',
    consumer     TEXT NOT NULL,
    consumer_ref TEXT NOT NULL,
    org_id       TEXT NOT NULL DEFAULT '',
    acquired_at  INTEGER NOT NULL,
    expires_at   INTEGER NOT NULL,
    released_at  INTEGER NOT NULL DEFAULT 0,
    outcome      TEXT NOT NULL DEFAULT ''
);
CREATE INDEX machine_leases_machine_active ON machine_leases(machine_id, released_at, expires_at);
CREATE INDEX machine_leases_node_active ON machine_leases(node_id, released_at, expires_at);

CREATE TABLE runner_profiles (
    id                 TEXT PRIMARY KEY,
    org_id             TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    name               TEXT NOT NULL,
    match_labels_json  TEXT NOT NULL DEFAULT '[]',
    pool_ids_json      TEXT NOT NULL DEFAULT '[]',
    execution_mode     TEXT NOT NULL DEFAULT 'auto',
    require_docker     INTEGER NOT NULL DEFAULT 0,
    image              TEXT NOT NULL DEFAULT '',
    arch               TEXT NOT NULL DEFAULT '',
    cpu_milli          INTEGER NOT NULL DEFAULT 2000,
    memory_mb          INTEGER NOT NULL DEFAULT 2048,
    timeout_minutes    INTEGER NOT NULL DEFAULT 60,
    allow_public_repos INTEGER NOT NULL DEFAULT 0,
    allow_fork_prs     INTEGER NOT NULL DEFAULT 0,
    cache_enabled      INTEGER NOT NULL DEFAULT 1,
    enabled            INTEGER NOT NULL DEFAULT 1,
    created_at         INTEGER NOT NULL,
    updated_at         INTEGER NOT NULL,
    UNIQUE (org_id, name)
);
CREATE INDEX runner_profiles_org ON runner_profiles(org_id);

CREATE TABLE runner_jobs (
    id                     TEXT PRIMARY KEY,
    org_id                 TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    profile_id             TEXT NOT NULL DEFAULT '',
    github_installation_id INTEGER NOT NULL,
    github_repo_id         INTEGER NOT NULL,
    github_repo_full_name  TEXT NOT NULL,
    github_run_id          INTEGER NOT NULL,
    github_job_id          INTEGER NOT NULL UNIQUE,
    head_sha               TEXT NOT NULL DEFAULT '',
    is_private             INTEGER NOT NULL DEFAULT 1,
    is_fork_pr             INTEGER NOT NULL DEFAULT 0,
    is_pr                  INTEGER NOT NULL DEFAULT 0,
    labels_json            TEXT NOT NULL DEFAULT '[]',
    status                 TEXT NOT NULL,
    execution_mode         TEXT NOT NULL DEFAULT 'auto',
    tier_used              TEXT NOT NULL DEFAULT '',
    node_id                TEXT NOT NULL DEFAULT '',
    machine_id             TEXT NOT NULL DEFAULT '',
    lease_id               TEXT NOT NULL DEFAULT '',
    container_id           TEXT NOT NULL DEFAULT '',
    error                  TEXT NOT NULL DEFAULT '',
    queued_at              INTEGER NOT NULL,
    started_at             INTEGER NOT NULL DEFAULT 0,
    finished_at            INTEGER NOT NULL DEFAULT 0,
    billable_seconds       INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX runner_jobs_org_queued ON runner_jobs(org_id, queued_at DESC);
CREATE INDEX runner_jobs_status ON runner_jobs(status, queued_at);
CREATE INDEX runner_jobs_machine ON runner_jobs(machine_id, status);
