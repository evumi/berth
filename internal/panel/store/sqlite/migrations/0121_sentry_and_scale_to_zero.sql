-- Sentry-compatible error ingestion keys per (org, service, environment) with unique numeric
-- project IDs required by official Sentry SDK DSN parsers, plus stateless service Scale-to-Zero
-- configuration and sleep/activity timestamps.
CREATE TABLE otel_sentry_keys (
    project_num     INTEGER PRIMARY KEY,
    org_id          TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    project_id      TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    service_id      TEXT NOT NULL REFERENCES services(id) ON DELETE CASCADE,
    environment_id  TEXT NOT NULL REFERENCES environments(id) ON DELETE CASCADE,
    public_key      TEXT NOT NULL,
    created_by      TEXT NOT NULL DEFAULT '',
    created_at      INTEGER NOT NULL,
    UNIQUE(org_id, service_id, environment_id)
);
CREATE INDEX otel_sentry_keys_org_svc ON otel_sentry_keys(org_id, service_id);

ALTER TABLE services ADD COLUMN scale_to_zero TEXT NOT NULL DEFAULT '';
ALTER TABLE services ADD COLUMN sleeping_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE services ADD COLUMN last_active_at INTEGER NOT NULL DEFAULT 0;
CREATE INDEX services_scale_to_zero ON services(org_id)
    WHERE scale_to_zero <> '' AND deleting_at = 0 AND paused_at = 0;
