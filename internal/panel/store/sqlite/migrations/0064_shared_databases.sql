-- Org-shared databases (ARCHITECTURE "Org-shared databases"): a project's Postgres or Redis
-- that services of the org's other projects may link to. Nothing is shared by this migration.
CREATE TABLE shared_databases (
    service_id   TEXT PRIMARY KEY REFERENCES services(id) ON DELETE CASCADE,
    org_id       TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    project_id   TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    gateway_port INTEGER NOT NULL CHECK (gateway_port BETWEEN 7310 AND 7373),
    shared_by    TEXT NOT NULL DEFAULT '',
    shared_at    INTEGER NOT NULL
);
CREATE UNIQUE INDEX shared_databases_port ON shared_databases(org_id, gateway_port);
