-- What a service was created as. The credential reveal (AGENTS.md rule 3) needs the service to
-- have been created as the database it is now, so turning an app's source into a database never
-- reveals the app's own variables. Existing database services are what they are today.
ALTER TABLE services ADD COLUMN created_database_kind TEXT NOT NULL DEFAULT '';
UPDATE services SET created_database_kind = COALESCE(json_extract(source, '$.database_kind'), '')
    WHERE json_extract(source, '$.type') = 'database';

-- A database that has not been placed reserves nothing: its port is reserved on the node it is
-- placed on, at that time. Unplaced rows ('') may share a port.
DROP INDEX database_external_ports;
CREATE UNIQUE INDEX database_external_ports ON database_external_access(node_id, port)
    WHERE enabled = 1 AND port > 0 AND node_id <> '';

-- The external port an instance was started with. While the instance is live (starting, healthy,
-- draining) its container publishes the port, so the port stays reserved on that node even after
-- external access is turned off or moved to another port (state "closing" in the API).
CREATE TABLE database_external_holds (
    instance_id    TEXT PRIMARY KEY REFERENCES instances(id) ON DELETE CASCADE,
    org_id         TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    service_id     TEXT NOT NULL REFERENCES services(id) ON DELETE CASCADE,
    node_id        TEXT NOT NULL,
    port           INTEGER NOT NULL,
    container_port INTEGER NOT NULL,
    created_at     INTEGER NOT NULL
);
CREATE INDEX database_external_holds_node ON database_external_holds(node_id, port);
CREATE INDEX database_external_holds_svc ON database_external_holds(org_id, service_id);

-- Instances that are live now were started with their database's current external port.
INSERT OR IGNORE INTO database_external_holds(instance_id, org_id, service_id, node_id, port, container_port, created_at)
    SELECT i.id, i.org_id, i.service_id, i.node_id, a.port, s.port, i.created_at
    FROM instances i
    JOIN database_external_access a ON a.service_id = i.service_id AND a.org_id = i.org_id
    JOIN services s ON s.id = i.service_id
    JOIN environments e ON e.id = i.environment_id
    WHERE a.enabled = 1 AND a.port > 0 AND a.node_id <> '' AND a.node_id = i.node_id AND s.port > 0
        AND e.kind = 'production' AND i.state IN ('starting', 'healthy', 'draining');

-- A node that is deleted no longer pins a database's external access.
UPDATE database_external_access SET node_id = '' WHERE node_id <> '' AND node_id NOT IN (SELECT id FROM nodes);
