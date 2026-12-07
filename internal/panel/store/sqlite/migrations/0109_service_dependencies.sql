-- Declared service-to-service dependencies within one project (e.g. an app calling an internal
-- upstream app service). Kept separate from service_links, which tracks database credential links.

CREATE TABLE service_dependencies (
    org_id            TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    project_id        TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    source_service_id TEXT NOT NULL REFERENCES services(id) ON DELETE CASCADE,
    target_service_id TEXT NOT NULL REFERENCES services(id) ON DELETE CASCADE,
    env_key           TEXT NOT NULL DEFAULT '',
    created_by        TEXT NOT NULL DEFAULT '',
    created_at        INTEGER NOT NULL,
    PRIMARY KEY (source_service_id, target_service_id),
    CHECK (source_service_id != target_service_id)
);
CREATE INDEX service_dependencies_project ON service_dependencies(org_id, project_id);
