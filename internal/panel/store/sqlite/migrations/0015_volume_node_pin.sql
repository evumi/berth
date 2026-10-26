-- The node holding a service's volumes in one environment (volumes are node-local Docker
-- volumes). Recorded when a copy first gets a container there; the deployer pins every later copy
-- to it. Before this table the pin was read from recent deployments only and could be lost.
CREATE TABLE volume_nodes (
    org_id         TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    service_id     TEXT NOT NULL REFERENCES services(id) ON DELETE CASCADE,
    environment_id TEXT NOT NULL REFERENCES environments(id) ON DELETE CASCADE,
    node_id        TEXT NOT NULL,
    PRIMARY KEY (service_id, environment_id)
);
CREATE INDEX volume_nodes_org ON volume_nodes(org_id);

-- A service with volumes is stateful unless volume_overlap is set: never two copies on one
-- volume by accident. Services that already ran several replicas on their volumes did share
-- them, so they keep doing so explicitly (volume_overlap); single-replica ones become stateful.
UPDATE services SET volume_overlap = 1
    WHERE volume_overlap = 0 AND stateful = 0 AND replicas > 1
    AND json_valid(volumes) AND json_type(volumes) = 'array' AND json_array_length(volumes) > 0
    AND NOT (json_valid(source) AND json_extract(source, '$.type') = 'database');
UPDATE services SET stateful = 1, strategy = 'recreate', replicas = 1
    WHERE volume_overlap = 0 AND stateful = 0
    AND json_valid(volumes) AND json_type(volumes) = 'array' AND json_array_length(volumes) > 0;
