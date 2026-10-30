-- Shared preview databases (ARCHITECTURE "Shared preview databases"). Existing database
-- services get no row and keep one database per preview environment: nothing is moved,
-- merged or deleted by this migration. New databases and explicit switches add a row.
CREATE TABLE preview_databases (
    service_id   TEXT PRIMARY KEY REFERENCES services(id) ON DELETE CASCADE,
    org_id       TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    project_id   TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    mode         TEXT NOT NULL CHECK (mode IN ('shared', 'environment')),
    gateway_port INTEGER NOT NULL CHECK (gateway_port BETWEEN 7310 AND 7373),
    updated_by   TEXT NOT NULL DEFAULT '',
    updated_at   INTEGER NOT NULL
);
CREATE UNIQUE INDEX preview_databases_port ON preview_databases(project_id, gateway_port);
CREATE INDEX preview_databases_org ON preview_databases(org_id, project_id);
