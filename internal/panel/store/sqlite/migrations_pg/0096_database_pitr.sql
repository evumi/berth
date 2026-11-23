-- PostgreSQL point-in-time recovery (ARCHITECTURE "Database point-in-time recovery"): the
-- switch and archiver state per database environment, physical base backups, gaps in the
-- archived WAL, and restores into new services. No secrets: storage credentials come from the
-- org's backup target. LSNs are text ("X/Y").
CREATE TABLE database_pitr (
    org_id            TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    service_id        TEXT NOT NULL REFERENCES services(id) ON DELETE CASCADE,
    environment_id    TEXT NOT NULL,
    enabled           BIGINT NOT NULL DEFAULT 0,
    window_days       BIGINT NOT NULL DEFAULT 7,
    status            TEXT NOT NULL DEFAULT 'disabled',
    status_detail     TEXT NOT NULL DEFAULT '',
    node_id           TEXT NOT NULL DEFAULT '',
    container_id      TEXT NOT NULL DEFAULT '',
    timeline          BIGINT NOT NULL DEFAULT 0,
    archived_lsn      TEXT NOT NULL DEFAULT '',
    server_lsn        TEXT NOT NULL DEFAULT '',
    lag_bytes         BIGINT NOT NULL DEFAULT 0,
    recoverable_until BIGINT NOT NULL DEFAULT 0,
    slot_wal_status   TEXT NOT NULL DEFAULT '',
    storage_bytes     BIGINT NOT NULL DEFAULT 0,
    reported_at       BIGINT NOT NULL DEFAULT 0,
    alert_state       TEXT NOT NULL DEFAULT '',
    enabled_by        TEXT NOT NULL DEFAULT '',
    enabled_at        BIGINT NOT NULL DEFAULT 0,
    updated_at        BIGINT NOT NULL,
    PRIMARY KEY (service_id, environment_id)
);
CREATE INDEX database_pitr_enabled ON database_pitr(enabled);

CREATE TABLE database_pitr_bases (
    id             TEXT PRIMARY KEY,
    org_id         TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    service_id     TEXT NOT NULL REFERENCES services(id) ON DELETE CASCADE,
    environment_id TEXT NOT NULL,
    status         TEXT NOT NULL,
    trigger        TEXT NOT NULL DEFAULT '',
    object_key     TEXT NOT NULL DEFAULT '',
    meta_key       TEXT NOT NULL DEFAULT '',
    size_bytes     BIGINT NOT NULL DEFAULT 0,
    start_lsn      TEXT NOT NULL DEFAULT '',
    end_lsn        TEXT NOT NULL DEFAULT '',
    timeline       BIGINT NOT NULL DEFAULT 0,
    server_version TEXT NOT NULL DEFAULT '',
    started_at     BIGINT NOT NULL,
    finished_at    BIGINT NOT NULL DEFAULT 0,
    error          TEXT NOT NULL DEFAULT '',
    created_by     TEXT NOT NULL DEFAULT ''
);
CREATE INDEX database_pitr_bases_svc ON database_pitr_bases(org_id, service_id, environment_id, started_at);

CREATE TABLE database_pitr_gaps (
    id             TEXT PRIMARY KEY,
    org_id         TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    service_id     TEXT NOT NULL REFERENCES services(id) ON DELETE CASCADE,
    environment_id TEXT NOT NULL,
    timeline       BIGINT NOT NULL,
    from_lsn       TEXT NOT NULL,
    to_lsn         TEXT NOT NULL,
    from_at        BIGINT NOT NULL,
    to_at          BIGINT NOT NULL,
    reason         TEXT NOT NULL DEFAULT '',
    detected_at    BIGINT NOT NULL,
    UNIQUE (service_id, environment_id, timeline, from_lsn)
);

CREATE TABLE database_pitr_restores (
    id                    TEXT PRIMARY KEY,
    org_id                TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    source_service_id     TEXT NOT NULL REFERENCES services(id) ON DELETE CASCADE,
    source_environment_id TEXT NOT NULL,
    new_service_id        TEXT NOT NULL DEFAULT '',
    new_environment_id    TEXT NOT NULL DEFAULT '',
    node_id               TEXT NOT NULL DEFAULT '',
    target_time           BIGINT NOT NULL,
    base_id               TEXT NOT NULL DEFAULT '',
    status                TEXT NOT NULL,
    replayed_until        BIGINT NOT NULL DEFAULT 0,
    error                 TEXT NOT NULL DEFAULT '',
    created_by            TEXT NOT NULL DEFAULT '',
    created_at            BIGINT NOT NULL,
    updated_at            BIGINT NOT NULL,
    finished_at           BIGINT NOT NULL DEFAULT 0
);
CREATE INDEX database_pitr_restores_svc ON database_pitr_restores(org_id, source_service_id, created_at);
