-- CI/CD machine tokens (bmt_) and service deploy hooks (bdh_).
-- Both tables are org-scoped; secrets are stored only as SHA-256 hashes.

CREATE TABLE machine_tokens (
    id               TEXT PRIMARY KEY,
    org_id           TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    project_id       TEXT REFERENCES projects(id) ON DELETE CASCADE,
    name             TEXT NOT NULL,
    role             TEXT NOT NULL CHECK (role IN ('viewer', 'member')),
    scopes_json      TEXT NOT NULL,
    allow_cidrs_json TEXT NOT NULL DEFAULT '[]',
    token_hash       BLOB NOT NULL UNIQUE,
    token_last4      TEXT NOT NULL,
    expires_at       INTEGER NOT NULL,
    created_by       TEXT NOT NULL,
    created_at       INTEGER NOT NULL,
    last_used_at     INTEGER NOT NULL DEFAULT 0,
    revoked_at       INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX machine_tokens_org ON machine_tokens(org_id, created_at DESC);

CREATE TABLE deploy_hooks (
    id                 TEXT PRIMARY KEY,
    org_id             TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    project_id         TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    service_id         TEXT NOT NULL REFERENCES services(id) ON DELETE CASCADE,
    environment_id     TEXT NOT NULL REFERENCES environments(id) ON DELETE CASCADE,
    name               TEXT NOT NULL,
    mode               TEXT NOT NULL CHECK (mode IN ('rebuild', 'redeploy', 'pull_image')),
    allow_ref_override INTEGER NOT NULL DEFAULT 0,
    token_hash         BLOB NOT NULL UNIQUE,
    token_last4        TEXT NOT NULL,
    created_by         TEXT NOT NULL,
    created_at         INTEGER NOT NULL,
    last_triggered_at  INTEGER NOT NULL DEFAULT 0,
    trigger_count      INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX deploy_hooks_org_svc ON deploy_hooks(org_id, service_id, created_at DESC);

-- Public status pages, 90-day uptime daily rollups, and public incidents.

CREATE TABLE uptime_daily_rollups (
    org_id         TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    monitor_id     TEXT NOT NULL REFERENCES uptime_monitors(id) ON DELETE CASCADE,
    day_utc        TEXT NOT NULL,
    total          INTEGER NOT NULL DEFAULT 0,
    ok             INTEGER NOT NULL DEFAULT 0,
    degraded       INTEGER NOT NULL DEFAULT 0,
    avg_latency_ms INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (org_id, monitor_id, day_utc)
);

CREATE TABLE status_pages (
    id              TEXT PRIMARY KEY,
    org_id          TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    slug            TEXT NOT NULL UNIQUE,
    title           TEXT NOT NULL,
    description     TEXT NOT NULL DEFAULT '',
    custom_domain   TEXT NOT NULL DEFAULT '',
    enabled         INTEGER NOT NULL DEFAULT 1,
    show_uptime_pct INTEGER NOT NULL DEFAULT 1,
    show_latency    INTEGER NOT NULL DEFAULT 0,
    created_at      INTEGER NOT NULL,
    updated_at      INTEGER NOT NULL
);
CREATE INDEX status_pages_org ON status_pages(org_id, created_at DESC);
CREATE UNIQUE INDEX status_pages_custom_domain ON status_pages(custom_domain) WHERE custom_domain <> '';

CREATE TABLE status_page_items (
    id           TEXT PRIMARY KEY,
    org_id       TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    page_id      TEXT NOT NULL REFERENCES status_pages(id) ON DELETE CASCADE,
    group_name   TEXT NOT NULL DEFAULT '',
    display_name TEXT NOT NULL,
    monitor_id   TEXT NOT NULL REFERENCES uptime_monitors(id) ON DELETE CASCADE,
    sort_order   INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX status_page_items_page ON status_page_items(org_id, page_id, sort_order, id);

CREATE TABLE status_incidents (
    id                     TEXT PRIMARY KEY,
    org_id                 TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    page_id                TEXT NOT NULL REFERENCES status_pages(id) ON DELETE CASCADE,
    title                  TEXT NOT NULL,
    status                 TEXT NOT NULL CHECK (status IN ('investigating', 'identified', 'monitoring', 'resolved')),
    impact                 TEXT NOT NULL CHECK (impact IN ('none', 'minor', 'major', 'critical')),
    affected_item_ids_json TEXT NOT NULL DEFAULT '[]',
    created_by             TEXT NOT NULL,
    created_at             INTEGER NOT NULL,
    updated_at             INTEGER NOT NULL,
    resolved_at            INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX status_incidents_page ON status_incidents(org_id, page_id, created_at DESC);

CREATE TABLE status_incident_updates (
    id          TEXT PRIMARY KEY,
    org_id      TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    incident_id TEXT NOT NULL REFERENCES status_incidents(id) ON DELETE CASCADE,
    status      TEXT NOT NULL CHECK (status IN ('investigating', 'identified', 'monitoring', 'resolved')),
    message     TEXT NOT NULL,
    created_by  TEXT NOT NULL,
    created_at  INTEGER NOT NULL
);
CREATE INDEX status_incident_updates_inc ON status_incident_updates(org_id, incident_id, created_at ASC);
