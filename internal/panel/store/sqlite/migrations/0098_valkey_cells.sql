-- Regional Valkey cells (docs/proposals/regional-platform-services.md §2.7). The project's
-- Valkey row stays the "home" cell; mode 'regional' adds one independent Valkey per extra
-- region in project_valkey_cells. An existing project keeps mode 'single' and no cell rows, so
-- an older binary (which ignores the new table and columns) keeps working.
ALTER TABLE project_valkeys ADD COLUMN mode TEXT NOT NULL DEFAULT 'single' CHECK (mode IN ('single', 'regional'));
-- The region the home cell runs in; '' until the project first goes regional.
ALTER TABLE project_valkeys ADD COLUMN home_region TEXT NOT NULL DEFAULT '';
-- The ordered region list the owner chose (a JSON array, home included): the order is the
-- fallback order of a node whose own region has no cell. '[]' while single.
ALTER TABLE project_valkeys ADD COLUMN regions TEXT NOT NULL DEFAULT '[]';

-- The additional cells (never the home one). service_id has no foreign key: the teardown deletes
-- the service before this row goes, like project_valkeys. The environment ACL users stay one row
-- per environment (valkey_users): every cell gets the same user and password.
CREATE TABLE project_valkey_cells (
    project_id      TEXT NOT NULL REFERENCES project_valkeys(project_id) ON DELETE CASCADE,
    org_id          TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    region          TEXT NOT NULL,
    service_id      TEXT NOT NULL,
    status          TEXT NOT NULL CHECK (status IN ('provisioning', 'ready', 'failed', 'deleting')),
    error           TEXT NOT NULL DEFAULT '',
    memory_limit_mb INTEGER NOT NULL,
    used_bytes      INTEGER NOT NULL DEFAULT 0,
    created_at      INTEGER NOT NULL,
    updated_at      INTEGER NOT NULL,
    PRIMARY KEY (project_id, region)
);
CREATE INDEX project_valkey_cells_org ON project_valkey_cells(org_id, project_id);
