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
