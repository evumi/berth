-- Database external access: an opt-in public host port for a database service's production
-- instance, filtered by an IP allowlist on the node. Ports are unique per node among enabled
-- rows; node_id is '' until the database is placed (then '' rows are unique among themselves).
CREATE TABLE database_external_access (
    service_id     TEXT PRIMARY KEY REFERENCES services(id) ON DELETE CASCADE,
    org_id         TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    enabled        INTEGER NOT NULL DEFAULT 0,
    requested_port INTEGER NOT NULL DEFAULT 0, -- 0 = auto
    port           INTEGER NOT NULL DEFAULT 0, -- assigned host port
    allow_cidrs    TEXT NOT NULL DEFAULT '[]', -- JSON []string, empty = every address
    node_id        TEXT NOT NULL DEFAULT '',
    updated_by     TEXT NOT NULL DEFAULT '',
    updated_at     INTEGER NOT NULL
);
CREATE INDEX database_external_access_org ON database_external_access(org_id);
CREATE UNIQUE INDEX database_external_ports ON database_external_access(node_id, port) WHERE enabled = 1 AND port > 0;

-- What the node's agent reports about enforcing those allowlists.
ALTER TABLE nodes ADD COLUMN external_allowlist INTEGER NOT NULL DEFAULT 0;
ALTER TABLE nodes ADD COLUMN external_allowlist_error TEXT NOT NULL DEFAULT '';
ALTER TABLE nodes ADD COLUMN external_ports INTEGER NOT NULL DEFAULT 0;
