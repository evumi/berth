-- Database external access in multi-ingress mode (ARCHITECTURE §14 "Multi-ingress"): besides the
-- node the port is reserved on, the ingress nodes listed here listen on the same port and forward
-- to the database over the private network. Off by default (multi_ingress = 0).
ALTER TABLE database_external_access ADD COLUMN multi_ingress INTEGER NOT NULL DEFAULT 0;

-- A platform admin authorizes a node to host such listeners (admin-owned: UpsertNode never writes
-- it), so no tenant can squat a port on nodes the admin did not offer.
ALTER TABLE nodes ADD COLUMN database_ingress INTEGER NOT NULL DEFAULT 0;

-- position orders the nodes DNS prefers (lowest first).
CREATE TABLE database_external_ingress (
    service_id TEXT NOT NULL REFERENCES services(id) ON DELETE CASCADE,
    org_id     TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    node_id    TEXT NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
    position   INTEGER NOT NULL DEFAULT 0,
    created_at INTEGER NOT NULL,
    PRIMARY KEY (service_id, node_id)
);
CREATE INDEX database_external_ingress_node ON database_external_ingress(node_id);
CREATE INDEX database_external_ingress_org ON database_external_ingress(org_id);
