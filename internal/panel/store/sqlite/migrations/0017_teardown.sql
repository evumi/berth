-- Deletion tombstones (ARCHITECTURE §17). A delete marks the service (or the project and its
-- services) first; nothing is deployed for it from then on. The rows go once every container is
-- stopped or queued for removal; a crash in between leaves the mark, and the orchestrator
-- finishes the delete at startup.
ALTER TABLE services ADD COLUMN deleting_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE projects ADD COLUMN deleting_at INTEGER NOT NULL DEFAULT 0;

-- The durable cleanup queue: containers, volumes and networks a stop or delete could not remove
-- yet because the node was unreachable (or a volume was still in use). Keyed by node; no foreign
-- keys, because the rows that caused an entry (service, instance) are usually gone already.
-- The id is deterministic per (kind, node, target), so queueing twice is one entry.
CREATE TABLE removals (
    id             TEXT PRIMARY KEY,
    org_id         TEXT NOT NULL,
    node_id        TEXT NOT NULL,
    kind           TEXT NOT NULL CHECK (kind IN ('container', 'instance', 'volumes', 'network')),
    container_id   TEXT NOT NULL DEFAULT '',
    instance_id    TEXT NOT NULL DEFAULT '',
    service_id     TEXT NOT NULL DEFAULT '',
    environment_id TEXT NOT NULL DEFAULT '',
    to_state       TEXT NOT NULL DEFAULT '',
    attempts       INTEGER NOT NULL DEFAULT 0,
    last_error     TEXT NOT NULL DEFAULT '',
    created_at     INTEGER NOT NULL
);
CREATE INDEX removals_node ON removals(node_id, created_at);
