-- Built-in privacy-preserving hourly edge traffic rollups (30-day retention)
-- and service-level edge HTTP redirect rules.

CREATE TABLE edge_traffic_hourly (
    org_id                    TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    service_id                TEXT NOT NULL REFERENCES services(id) ON DELETE CASCADE,
    environment_id            TEXT NOT NULL REFERENCES environments(id) ON DELETE CASCADE,
    hour_unix                 BIGINT NOT NULL,
    requests                  BIGINT NOT NULL DEFAULT 0,
    pages                     BIGINT NOT NULL DEFAULT 0,
    errors                    BIGINT NOT NULL DEFAULT 0,
    bytes                     BIGINT NOT NULL DEFAULT 0,
    status_2xx                BIGINT NOT NULL DEFAULT 0,
    status_3xx                BIGINT NOT NULL DEFAULT 0,
    status_4xx                BIGINT NOT NULL DEFAULT 0,
    status_5xx                BIGINT NOT NULL DEFAULT 0,
    api_requests              BIGINT NOT NULL DEFAULT 0,
    bot_requests              BIGINT NOT NULL DEFAULT 0,
    monitor_requests          BIGINT NOT NULL DEFAULT 0,
    prefetch_requests         BIGINT NOT NULL DEFAULT 0,
    asset_requests            BIGINT NOT NULL DEFAULT 0,
    asset_bytes               BIGINT NOT NULL DEFAULT 0,
    probe_requests            BIGINT NOT NULL DEFAULT 0,
    visitor_hll               BYTEA NOT NULL,
    top_pages_json            TEXT NOT NULL DEFAULT '[]',
    top_pages_other           BIGINT NOT NULL DEFAULT 0,
    broken_links_json         TEXT NOT NULL DEFAULT '[]',
    broken_links_other        BIGINT NOT NULL DEFAULT 0,
    top_referrers_json        TEXT NOT NULL DEFAULT '[]',
    top_referrers_other       BIGINT NOT NULL DEFAULT 0,
    status_codes_json         TEXT NOT NULL DEFAULT '[]',
    status_codes_other        BIGINT NOT NULL DEFAULT 0,
    top_probes_json           TEXT NOT NULL DEFAULT '[]',
    top_probes_other          BIGINT NOT NULL DEFAULT 0,
    top_assets_json           TEXT NOT NULL DEFAULT '[]',
    top_assets_other_requests BIGINT NOT NULL DEFAULT 0,
    top_assets_other_bytes    BIGINT NOT NULL DEFAULT 0,
    ingress_nodes_json        TEXT NOT NULL DEFAULT '[]',
    PRIMARY KEY (org_id, service_id, environment_id, hour_unix)
);
CREATE INDEX edge_traffic_hourly_hour ON edge_traffic_hourly(hour_unix);

CREATE TABLE service_edge_redirects (
    id          TEXT PRIMARY KEY,
    org_id      TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    service_id  TEXT NOT NULL REFERENCES services(id) ON DELETE CASCADE,
    source_path TEXT NOT NULL,
    target_url  TEXT NOT NULL,
    status_code BIGINT NOT NULL DEFAULT 301,
    created_by  TEXT NOT NULL DEFAULT '',
    created_at  BIGINT NOT NULL,
    updated_at  BIGINT NOT NULL,
    UNIQUE (org_id, service_id, source_path)
);
CREATE INDEX service_edge_redirects_org_svc ON service_edge_redirects(org_id, service_id);
