CREATE TABLE http_metrics (
    org_id TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    service_id TEXT NOT NULL REFERENCES services(id) ON DELETE CASCADE,
    environment_id TEXT NOT NULL REFERENCES environments(id) ON DELETE CASCADE,
    node_id TEXT NOT NULL,
    router TEXT NOT NULL,
    at INTEGER NOT NULL,
    last_sample INTEGER NOT NULL,
    seconds REAL NOT NULL CHECK(seconds > 0),
    statuses TEXT NOT NULL,
    PRIMARY KEY(org_id, service_id, environment_id, at, node_id, router)
) WITHOUT ROWID;
CREATE INDEX http_metrics_at ON http_metrics(at);
