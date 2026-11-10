-- One move of a service with volumes to another node (core.ServiceMigration). The row outlives
-- the panel process: a restart reads phase to know whether the source still holds the only data,
-- and the source volumes of a done move are removed once source_cleanup_at has passed.
CREATE TABLE service_migrations (
    id                TEXT PRIMARY KEY,
    org_id            TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    service_id        TEXT NOT NULL REFERENCES services(id) ON DELETE CASCADE,
    environment_id    TEXT NOT NULL REFERENCES environments(id) ON DELETE CASCADE,
    from_node_id      TEXT NOT NULL,
    to_node_id        TEXT NOT NULL,
    state             TEXT NOT NULL,
    phase             TEXT NOT NULL DEFAULT '',
    reason            TEXT NOT NULL DEFAULT '',
    volumes           TEXT NOT NULL DEFAULT '[]',
    created_by        TEXT NOT NULL DEFAULT '',
    created_at        INTEGER NOT NULL,
    finished_at       INTEGER NOT NULL DEFAULT 0,
    source_cleanup_at INTEGER NOT NULL DEFAULT 0,
    source_removed_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX service_migrations_service ON service_migrations(org_id, service_id, created_at);
-- Two moves of one service's volumes at once would copy data a writer is changing.
CREATE UNIQUE INDEX service_migrations_moving ON service_migrations(service_id, environment_id) WHERE state = 'moving';
