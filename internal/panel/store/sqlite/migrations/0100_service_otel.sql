-- Service OpenTelemetry (docs/proposals/service-otel.md):
-- 1. Add 'otel' project capability to project_capabilities CHECK constraint.
-- 2. Add per-service otel JSON settings column.
-- 3. Add org-scoped otel_destinations table (headers sealed with org DEK).

CREATE TABLE project_capabilities_new (
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    org_id TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    name TEXT NOT NULL CHECK (name IN ('cron','kv','queues','alarms','storage','analytics','otel')),
    enabled_at INTEGER NOT NULL,
    enabled_by TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (project_id, name)
);
INSERT INTO project_capabilities_new SELECT * FROM project_capabilities;
DROP TABLE project_capabilities;
ALTER TABLE project_capabilities_new RENAME TO project_capabilities;
CREATE INDEX project_capabilities_org ON project_capabilities(org_id, project_id);

ALTER TABLE services ADD COLUMN otel TEXT NOT NULL DEFAULT '';
ALTER TABLE services ADD COLUMN extra_ports TEXT NOT NULL DEFAULT '';

CREATE TABLE otel_destinations (
    id TEXT PRIMARY KEY,
    org_id TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    name TEXT NOT NULL,
    target_type TEXT NOT NULL DEFAULT 'external' CHECK (target_type IN ('external','service')),
    protocol TEXT NOT NULL CHECK (protocol IN ('http','grpc')),
    endpoint TEXT NOT NULL DEFAULT '',
    target_service_id TEXT NOT NULL DEFAULT '',
    target_port INTEGER NOT NULL DEFAULT 0,
    header_meta TEXT NOT NULL DEFAULT '[]',
    headers BLOB,
    headers_nonce BLOB,
    signals TEXT NOT NULL DEFAULT '["traces","metrics","logs"]',
    project_ids TEXT NOT NULL DEFAULT '[]',
    include_previews INTEGER NOT NULL DEFAULT 0,
    trace_url_template TEXT NOT NULL DEFAULT '',
    enabled INTEGER NOT NULL DEFAULT 1,
    created_by TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL,
    last_success_at INTEGER NOT NULL DEFAULT 0,
    last_error_at INTEGER NOT NULL DEFAULT 0,
    last_error_class TEXT NOT NULL DEFAULT '',
    UNIQUE (org_id, name)
);
CREATE INDEX otel_destinations_org ON otel_destinations(org_id);
