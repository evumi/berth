-- Service OpenTelemetry (docs/proposals/service-otel.md):
-- 1. Add 'otel' project capability to project_capabilities CHECK constraint.
-- 2. Add per-service otel and extra_ports JSON settings columns.
-- 3. Add org-scoped otel_destinations table (headers sealed with org DEK).

ALTER TABLE project_capabilities DROP CONSTRAINT IF EXISTS project_capabilities_name_check;
ALTER TABLE project_capabilities ADD CONSTRAINT project_capabilities_name_check
    CHECK (name IN ('cron','kv','queues','alarms','storage','analytics','otel'));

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
    target_port BIGINT NOT NULL DEFAULT 0,
    header_meta TEXT NOT NULL DEFAULT '[]',
    headers BYTEA,
    headers_nonce BYTEA,
    signals TEXT NOT NULL DEFAULT '["traces","metrics","logs"]',
    project_ids TEXT NOT NULL DEFAULT '[]',
    include_previews BIGINT NOT NULL DEFAULT 0,
    trace_url_template TEXT NOT NULL DEFAULT '',
    enabled BIGINT NOT NULL DEFAULT 1,
    created_by TEXT NOT NULL DEFAULT '',
    created_at BIGINT NOT NULL,
    updated_at BIGINT NOT NULL,
    last_success_at BIGINT NOT NULL DEFAULT 0,
    last_error_at BIGINT NOT NULL DEFAULT 0,
    last_error_class TEXT NOT NULL DEFAULT '',
    UNIQUE (org_id, name)
);
CREATE INDEX otel_destinations_org ON otel_destinations(org_id);
