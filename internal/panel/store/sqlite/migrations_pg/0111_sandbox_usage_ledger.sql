-- Append-only sandbox metering ledger decoupled from 7-day sandbox row pruning
-- (docs/proposals/sandbox-platform.md).

CREATE TABLE sandbox_usage_slices (
    org_id              TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    project_id          TEXT NOT NULL DEFAULT '',
    sandbox_id          TEXT NOT NULL,
    external_user_id    TEXT NOT NULL DEFAULT '',
    template            TEXT NOT NULL DEFAULT '',
    node_id             TEXT NOT NULL DEFAULT '',
    state               TEXT NOT NULL,
    storage_mode        TEXT NOT NULL DEFAULT 'tmpfs',
    cpu_milli           BIGINT NOT NULL DEFAULT 0,
    memory_mb           BIGINT NOT NULL DEFAULT 0,
    disk_mb             BIGINT NOT NULL DEFAULT 0,
    window_start        BIGINT NOT NULL,
    duration_seconds    BIGINT NOT NULL DEFAULT 0,
    vcpu_seconds        DOUBLE PRECISION NOT NULL DEFAULT 0,
    cpu_core_seconds    DOUBLE PRECISION NOT NULL DEFAULT 0,
    memory_gib_seconds  DOUBLE PRECISION NOT NULL DEFAULT 0,
    storage_gib_seconds DOUBLE PRECISION NOT NULL DEFAULT 0,
    net_rx_bytes        BIGINT NOT NULL DEFAULT 0,
    net_tx_bytes        BIGINT NOT NULL DEFAULT 0,
    data_rx_bytes       BIGINT NOT NULL DEFAULT 0,
    data_tx_bytes       BIGINT NOT NULL DEFAULT 0,
    exec_count          BIGINT NOT NULL DEFAULT 0,
    PRIMARY KEY (sandbox_id, window_start)
);
CREATE INDEX sandbox_usage_slices_org_win ON sandbox_usage_slices(org_id, window_start);
CREATE INDEX sandbox_usage_slices_org_proj_win ON sandbox_usage_slices(org_id, project_id, window_start);
CREATE INDEX sandbox_usage_slices_org_user_win ON sandbox_usage_slices(org_id, external_user_id, window_start);

CREATE TABLE sandbox_usage_daily (
    org_id              TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    day_utc             TEXT NOT NULL,
    project_id          TEXT NOT NULL DEFAULT '',
    external_user_id    TEXT NOT NULL DEFAULT '',
    template            TEXT NOT NULL DEFAULT '',
    active_seconds      BIGINT NOT NULL DEFAULT 0,
    paused_seconds      BIGINT NOT NULL DEFAULT 0,
    stopped_seconds     BIGINT NOT NULL DEFAULT 0,
    vcpu_seconds        DOUBLE PRECISION NOT NULL DEFAULT 0,
    cpu_core_seconds    DOUBLE PRECISION NOT NULL DEFAULT 0,
    memory_gib_seconds  DOUBLE PRECISION NOT NULL DEFAULT 0,
    storage_gib_hours   DOUBLE PRECISION NOT NULL DEFAULT 0,
    net_rx_bytes        BIGINT NOT NULL DEFAULT 0,
    net_tx_bytes        BIGINT NOT NULL DEFAULT 0,
    data_rx_bytes       BIGINT NOT NULL DEFAULT 0,
    data_tx_bytes       BIGINT NOT NULL DEFAULT 0,
    exec_count          BIGINT NOT NULL DEFAULT 0,
    PRIMARY KEY (org_id, day_utc, project_id, external_user_id, template)
);
CREATE INDEX sandbox_usage_daily_org_day ON sandbox_usage_daily(org_id, day_utc);
