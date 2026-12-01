-- Unified node port reservations, service public TCP/UDP ports, and org public port quotas
-- (docs/proposals/public-tcp-udp.md).

ALTER TABLE orgs ADD COLUMN max_public_ports INTEGER NOT NULL DEFAULT 0;

CREATE TABLE node_port_reservations (
    node_id        TEXT NOT NULL,
    protocol       TEXT NOT NULL,
    host_port      INTEGER NOT NULL,
    org_id         TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    service_id     TEXT NOT NULL REFERENCES services(id) ON DELETE CASCADE,
    container_port INTEGER NOT NULL DEFAULT 0,
    mode           TEXT NOT NULL DEFAULT 'direct',
    created_at     INTEGER NOT NULL,
    PRIMARY KEY (node_id, protocol, host_port)
);
CREATE INDEX node_port_reservations_org ON node_port_reservations(org_id);
CREATE INDEX node_port_reservations_service ON node_port_reservations(service_id);

-- Backfill existing database external access port reservations (TCP) into the unified table
-- so database ports and ordinary service ports never collide on a node.
INSERT INTO node_port_reservations (node_id, protocol, host_port, org_id, service_id, container_port, mode, created_at)
SELECT a.node_id, 'tcp', a.port, a.org_id, a.service_id, 0, 'database', a.updated_at
FROM database_external_access a
WHERE a.enabled = 1 AND a.port > 0 AND a.node_id <> ''
ON CONFLICT (node_id, protocol, host_port) DO NOTHING;

INSERT INTO node_port_reservations (node_id, protocol, host_port, org_id, service_id, container_port, mode, created_at)
SELECT g.node_id, 'tcp', a.port, g.org_id, g.service_id, 0, 'database_ingress', g.created_at
FROM database_external_ingress g
JOIN database_external_access a ON a.service_id = g.service_id AND a.org_id = g.org_id
WHERE a.enabled = 1 AND a.multi_ingress = 1 AND a.port > 0 AND g.node_id <> '' AND g.node_id <> a.node_id
ON CONFLICT (node_id, protocol, host_port) DO NOTHING;

CREATE TABLE service_public_ports (
    id               TEXT PRIMARY KEY,
    org_id           TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    service_id       TEXT NOT NULL REFERENCES services(id) ON DELETE CASCADE,
    container_port   INTEGER NOT NULL,
    protocol         TEXT NOT NULL,
    requested_port   INTEGER NOT NULL DEFAULT 0,
    host_port        INTEGER NOT NULL DEFAULT 0,
    mode             TEXT NOT NULL DEFAULT 'direct',
    allow_cidrs_json TEXT NOT NULL DEFAULT '[]',
    proxy_protocol   INTEGER NOT NULL DEFAULT 0,
    listener_node_id TEXT NOT NULL DEFAULT '',
    rate_limit_pps   INTEGER NOT NULL DEFAULT 0,
    created_at       INTEGER NOT NULL,
    updated_at       INTEGER NOT NULL
);
CREATE INDEX service_public_ports_org ON service_public_ports(org_id);
CREATE INDEX service_public_ports_service ON service_public_ports(service_id);
CREATE INDEX service_public_ports_listener_node ON service_public_ports(listener_node_id);

CREATE TABLE service_public_port_holds (
    instance_id    TEXT NOT NULL REFERENCES instances(id) ON DELETE CASCADE,
    org_id         TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    service_id     TEXT NOT NULL REFERENCES services(id) ON DELETE CASCADE,
    node_id        TEXT NOT NULL,
    protocol       TEXT NOT NULL,
    host_port      INTEGER NOT NULL,
    container_port INTEGER NOT NULL,
    created_at     INTEGER NOT NULL,
    PRIMARY KEY (instance_id, protocol, host_port)
);
CREATE INDEX service_public_port_holds_node ON service_public_port_holds(node_id, protocol, host_port);
CREATE INDEX service_public_port_holds_service ON service_public_port_holds(service_id);
CREATE INDEX service_public_port_holds_org ON service_public_port_holds(org_id);
