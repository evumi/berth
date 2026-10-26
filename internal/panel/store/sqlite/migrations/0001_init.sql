-- Times are INTEGER unix nanoseconds UTC; 0 means unset.
-- Every tenant table carries org_id; queries through OrgStore always filter on it.

CREATE TABLE users (
    id            TEXT PRIMARY KEY,
    email         TEXT NOT NULL UNIQUE COLLATE NOCASE,
    name          TEXT NOT NULL,
    password_hash TEXT NOT NULL,
    created_at    INTEGER NOT NULL
);

CREATE TABLE sessions (
    token_hash BLOB PRIMARY KEY,
    user_id    TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    expires_at INTEGER NOT NULL,
    created_at INTEGER NOT NULL
);
CREATE INDEX sessions_user ON sessions(user_id);

CREATE TABLE orgs (
    id            TEXT PRIMARY KEY,
    slug          TEXT NOT NULL UNIQUE,
    name          TEXT NOT NULL,
    created_at    INTEGER NOT NULL,
    max_services  INTEGER NOT NULL DEFAULT 0,
    max_memory_mb INTEGER NOT NULL DEFAULT 0,
    max_cpu_milli INTEGER NOT NULL DEFAULT 0,
    max_previews  INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE memberships (
    org_id     TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    user_id    TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    role       TEXT NOT NULL CHECK (role IN ('owner', 'member', 'viewer')),
    created_at INTEGER NOT NULL,
    PRIMARY KEY (org_id, user_id)
);
CREATE INDEX memberships_user ON memberships(user_id);

CREATE TABLE org_keys (
    org_id      TEXT PRIMARY KEY REFERENCES orgs(id) ON DELETE CASCADE,
    wrapped_dek BLOB NOT NULL,
    kek_version INTEGER NOT NULL,
    created_at  INTEGER NOT NULL
);

CREATE TABLE projects (
    id                 TEXT PRIMARY KEY,
    org_id             TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    slug               TEXT NOT NULL,
    name               TEXT NOT NULL,
    created_at         INTEGER NOT NULL,
    previews_enabled   INTEGER NOT NULL DEFAULT 0,
    preview_idle_hours INTEGER NOT NULL DEFAULT 0,
    UNIQUE (org_id, slug)
);

CREATE TABLE environments (
    id          TEXT PRIMARY KEY,
    org_id      TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    project_id  TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    kind        TEXT NOT NULL CHECK (kind IN ('production', 'preview')),
    name        TEXT NOT NULL,
    status      TEXT NOT NULL,
    pr_number   INTEGER NOT NULL DEFAULT 0,
    branch      TEXT NOT NULL DEFAULT '',
    head_sha    TEXT NOT NULL DEFAULT '',
    from_fork   INTEGER NOT NULL DEFAULT 0,
    last_active INTEGER NOT NULL DEFAULT 0,
    created_at  INTEGER NOT NULL,
    UNIQUE (project_id, name)
);
CREATE UNIQUE INDEX environments_one_production ON environments(project_id) WHERE kind = 'production';
CREATE INDEX environments_org ON environments(org_id, project_id);

CREATE TABLE services (
    id                 TEXT PRIMARY KEY,
    org_id             TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    project_id         TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    slug               TEXT NOT NULL,
    name               TEXT NOT NULL,
    source             TEXT NOT NULL, -- JSON core.Source
    github_repo_id     INTEGER NOT NULL DEFAULT 0, -- copy of source.github_repo_id for lookups
    port               INTEGER NOT NULL DEFAULT 0,
    public             INTEGER NOT NULL DEFAULT 0,
    replicas           INTEGER NOT NULL DEFAULT 1,
    strategy           TEXT NOT NULL,
    canary_percent     INTEGER NOT NULL DEFAULT 0,
    health             TEXT NOT NULL, -- JSON core.HealthCheck
    resources          TEXT NOT NULL, -- JSON core.Resources
    drain_seconds      INTEGER NOT NULL DEFAULT 0,
    stop_grace_seconds INTEGER NOT NULL DEFAULT 0,
    command            TEXT NOT NULL DEFAULT 'null', -- JSON []string
    stateful           INTEGER NOT NULL DEFAULT 0,
    volumes            TEXT NOT NULL DEFAULT 'null', -- JSON []core.Volume
    created_at         INTEGER NOT NULL,
    UNIQUE (project_id, slug)
);
CREATE INDEX services_org ON services(org_id, project_id);
CREATE INDEX services_repo ON services(github_repo_id) WHERE github_repo_id <> 0;

-- service_id is '' for env-wide variables so the unique key treats them consistently
-- (NULLs would never collide).
CREATE TABLE variables (
    id             TEXT PRIMARY KEY,
    org_id         TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    project_id     TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    environment_id TEXT NOT NULL REFERENCES environments(id) ON DELETE CASCADE,
    service_id     TEXT NOT NULL DEFAULT '',
    key            TEXT NOT NULL,
    ciphertext     BLOB NOT NULL,
    nonce          BLOB NOT NULL,
    last4          TEXT NOT NULL DEFAULT '',
    build_time     INTEGER NOT NULL DEFAULT 0,
    updated_by     TEXT NOT NULL DEFAULT '',
    updated_at     INTEGER NOT NULL,
    UNIQUE (environment_id, service_id, key)
);
CREATE INDEX variables_org ON variables(org_id, environment_id);

CREATE TABLE domains (
    id             TEXT PRIMARY KEY,
    org_id         TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    service_id     TEXT NOT NULL REFERENCES services(id) ON DELETE CASCADE,
    environment_id TEXT NOT NULL REFERENCES environments(id) ON DELETE CASCADE,
    hostname       TEXT NOT NULL UNIQUE COLLATE NOCASE,
    generated      INTEGER NOT NULL DEFAULT 0,
    cert_status    TEXT NOT NULL DEFAULT 'pending',
    cert_error     TEXT NOT NULL DEFAULT '',
    created_at     INTEGER NOT NULL
);
CREATE INDEX domains_org ON domains(org_id, service_id, environment_id);

CREATE TABLE deployments (
    id             TEXT PRIMARY KEY,
    org_id         TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    project_id     TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    service_id     TEXT NOT NULL REFERENCES services(id) ON DELETE CASCADE,
    environment_id TEXT NOT NULL REFERENCES environments(id) ON DELETE CASCADE,
    status         TEXT NOT NULL,
    trigger        TEXT NOT NULL DEFAULT '',
    commit_sha     TEXT NOT NULL DEFAULT '',
    commit_message TEXT NOT NULL DEFAULT '',
    image          TEXT NOT NULL DEFAULT '',
    rollback_of    TEXT NOT NULL DEFAULT '',
    error          TEXT NOT NULL DEFAULT '',
    created_by     TEXT NOT NULL DEFAULT '',
    created_at     INTEGER NOT NULL,
    started_at     INTEGER NOT NULL DEFAULT 0,
    finished_at    INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX deployments_org ON deployments(org_id, service_id, environment_id, created_at);
CREATE INDEX deployments_queued ON deployments(created_at) WHERE status = 'queued';

CREATE TABLE deploy_events (
    seq           INTEGER PRIMARY KEY AUTOINCREMENT,
    org_id        TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    deployment_id TEXT NOT NULL REFERENCES deployments(id) ON DELETE CASCADE,
    at            INTEGER NOT NULL,
    status        TEXT NOT NULL DEFAULT '',
    message       TEXT NOT NULL
);
CREATE INDEX deploy_events_dep ON deploy_events(deployment_id, seq);

CREATE TABLE build_logs (
    deployment_id TEXT PRIMARY KEY REFERENCES deployments(id) ON DELETE CASCADE,
    org_id        TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    log           BLOB NOT NULL
);

CREATE TABLE instances (
    id             TEXT PRIMARY KEY,
    org_id         TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    deployment_id  TEXT NOT NULL REFERENCES deployments(id) ON DELETE CASCADE,
    service_id     TEXT NOT NULL,
    environment_id TEXT NOT NULL,
    node_id        TEXT NOT NULL DEFAULT '',
    container_id   TEXT NOT NULL DEFAULT '',
    backend_addr   TEXT NOT NULL DEFAULT '',
    state          TEXT NOT NULL,
    weight         INTEGER NOT NULL DEFAULT 0,
    created_at     INTEGER NOT NULL
);
CREATE INDEX instances_dep ON instances(org_id, deployment_id);
CREATE INDEX instances_svc ON instances(org_id, service_id, environment_id);
CREATE INDEX instances_state ON instances(state);

CREATE TABLE metrics (
    org_id       TEXT NOT NULL,
    instance_id  TEXT NOT NULL,
    node_id      TEXT NOT NULL DEFAULT '',
    at           INTEGER NOT NULL,
    cpu_milli    INTEGER NOT NULL DEFAULT 0,
    memory_mb    INTEGER NOT NULL DEFAULT 0,
    net_rx_bytes INTEGER NOT NULL DEFAULT 0,
    net_tx_bytes INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (instance_id, at)
) WITHOUT ROWID;
CREATE INDEX metrics_at ON metrics(at);

CREATE TABLE audit_log (
    id       TEXT PRIMARY KEY,
    org_id   TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    actor_id TEXT NOT NULL DEFAULT '',
    action   TEXT NOT NULL,
    target   TEXT NOT NULL DEFAULT '',
    meta     TEXT NOT NULL DEFAULT '',
    at       INTEGER NOT NULL
);
CREATE INDEX audit_org_at ON audit_log(org_id, at);

CREATE TABLE github_installations (
    id              TEXT PRIMARY KEY,
    org_id          TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    installation_id INTEGER NOT NULL UNIQUE,
    account_login   TEXT NOT NULL DEFAULT '',
    created_at      INTEGER NOT NULL
);

CREATE TABLE nodes (
    id           TEXT PRIMARY KEY,
    name         TEXT NOT NULL,
    status       TEXT NOT NULL,
    ingress      INTEGER NOT NULL DEFAULT 0,
    worker       INTEGER NOT NULL DEFAULT 0,
    backend_ip   TEXT NOT NULL DEFAULT '',
    public_ip    TEXT NOT NULL DEFAULT '',
    mesh_relayed INTEGER NOT NULL DEFAULT 0,
    runsc        INTEGER NOT NULL DEFAULT 0,
    version      TEXT NOT NULL DEFAULT '',
    cpu_milli    INTEGER NOT NULL DEFAULT 0,
    memory_mb    INTEGER NOT NULL DEFAULT 0,
    cert_serial  TEXT NOT NULL DEFAULT '',
    last_seen    INTEGER NOT NULL DEFAULT 0,
    created_at   INTEGER NOT NULL
);

CREATE TABLE join_tokens (
    id         TEXT PRIMARY KEY,
    token_hash BLOB NOT NULL UNIQUE,
    ingress    INTEGER NOT NULL DEFAULT 0,
    expires_at INTEGER NOT NULL,
    used_at    INTEGER NOT NULL DEFAULT 0,
    created_by TEXT NOT NULL DEFAULT ''
);

CREATE TABLE certificates (
    id          TEXT PRIMARY KEY,
    domains     TEXT NOT NULL, -- JSON []string
    cert_pem    BLOB NOT NULL,
    key_cipher  BLOB NOT NULL,
    key_nonce   BLOB NOT NULL,
    not_after   INTEGER NOT NULL DEFAULT 0,
    renew_after INTEGER NOT NULL DEFAULT 0,
    updated_at  INTEGER NOT NULL
);

CREATE TABLE acme_tokens (
    token      TEXT PRIMARY KEY,
    key_auth   TEXT NOT NULL,
    expires_at INTEGER NOT NULL
);
