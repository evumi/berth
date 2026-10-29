-- Clustered databases (Postgres, MySQL, Redis, MongoDB) run as stable members: each has its own
-- volume on one node and a replication role. An instance names the member it runs.
ALTER TABLE instances ADD COLUMN member INTEGER NOT NULL DEFAULT 0;

CREATE TABLE db_members (
    org_id         TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    service_id     TEXT NOT NULL REFERENCES services(id) ON DELETE CASCADE,
    environment_id TEXT NOT NULL REFERENCES environments(id) ON DELETE CASCADE,
    ordinal        INTEGER NOT NULL CHECK (ordinal >= 0),
    node_id        TEXT NOT NULL,
    role           TEXT NOT NULL CHECK (role IN ('primary', 'replica', 'syncing')),
    created_at     INTEGER NOT NULL,
    PRIMARY KEY (service_id, environment_id, ordinal)
);
CREATE INDEX db_members_org ON db_members(org_id);
CREATE UNIQUE INDEX db_members_one_primary ON db_members(service_id, environment_id) WHERE role = 'primary';

-- An existing single-copy database becomes member 0, the primary, on the volume it already has.
INSERT INTO db_members (org_id, service_id, environment_id, ordinal, node_id, role, created_at)
    SELECT v.org_id, v.service_id, v.environment_id, 0, v.node_id, 'primary', CAST(strftime('%s', 'now') AS INTEGER) * 1000000000
    FROM volume_nodes v JOIN services s ON s.id = v.service_id
    WHERE json_valid(s.source) AND json_extract(s.source, '$.type') = 'database'
    AND json_extract(s.source, '$.database_kind') IN ('postgres', 'mysql', 'redis', 'mongodb');
