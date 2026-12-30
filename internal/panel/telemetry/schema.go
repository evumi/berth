package telemetry

import (
	"context"
	"database/sql"
	"fmt"
)

// newColumn is a column that a table got after its first release: CREATE TABLE IF NOT EXISTS
// leaves an older shard's table as it is. Names and types are constants of this package.
type newColumn struct{ table, name, typ string }

// addColumns adds the columns a shard's tables lack. The check and the change are one
// transaction that takes the write lock first, so two openers never add a column twice.
func addColumns(ctx context.Context, db *sql.DB, cols ...newColumn) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return err
	}
	done := false
	defer func() {
		if !done {
			_, _ = conn.ExecContext(context.WithoutCancel(ctx), `ROLLBACK`)
		}
	}()
	for _, c := range cols {
		have, err := hasColumn(ctx, conn, c.table, c.name)
		if err != nil {
			return err
		}
		if have {
			continue
		}
		if _, err := conn.ExecContext(ctx, `ALTER TABLE `+c.table+` ADD COLUMN `+c.name+` `+c.typ); err != nil {
			return fmt.Errorf("add %s.%s: %w", c.table, c.name, err)
		}
	}
	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		return err
	}
	done = true
	return nil
}

type rowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func hasColumn(ctx context.Context, db rowQuerier, table, column string) (bool, error) {
	var n int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?`, table, column).Scan(&n); err != nil {
		return false, fmt.Errorf("columns of %s: %w", table, err)
	}
	return n > 0, nil
}

func initSystemHotSchema(ctx context.Context, db *sql.DB) error {
	const ddl = `
CREATE TABLE IF NOT EXISTS rollup_watermarks (
	dataset      TEXT PRIMARY KEY,
	watermark_ts INTEGER NOT NULL,
	updated_at   INTEGER NOT NULL
) WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS node_metrics_1m (
	node_id         TEXT NOT NULL,
	at              INTEGER NOT NULL,
	detailed        INTEGER NOT NULL DEFAULT 0,
	mem_total_mb    INTEGER NOT NULL DEFAULT 0,
	mem_used_mb     INTEGER NOT NULL DEFAULT 0,
	workloads_mb    INTEGER NOT NULL DEFAULT 0,
	buildkit_mb     INTEGER NOT NULL DEFAULT 0,
	ingress_mb      INTEGER NOT NULL DEFAULT 0,
	proxies_mb      INTEGER NOT NULL DEFAULT 0,
	registry_mb     INTEGER NOT NULL DEFAULT 0,
	agent_mb        INTEGER NOT NULL DEFAULT 0,
	panel_mb        INTEGER NOT NULL DEFAULT 0,
	system_other_mb INTEGER NOT NULL DEFAULT 0,
	headscale_mb    INTEGER,
	PRIMARY KEY (node_id, at)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_node_metrics_1m_at ON node_metrics_1m(at);

CREATE TABLE IF NOT EXISTS node_metrics_1h (
	node_id             TEXT NOT NULL,
	hour_utc            INTEGER NOT NULL,
	detailed            INTEGER NOT NULL DEFAULT 0,
	mem_total_mb        INTEGER NOT NULL DEFAULT 0,
	mem_used_mb_avg     INTEGER NOT NULL DEFAULT 0,
	mem_used_mb_max     INTEGER NOT NULL DEFAULT 0,
	workloads_mb_avg    INTEGER NOT NULL DEFAULT 0,
	workloads_mb_max    INTEGER NOT NULL DEFAULT 0,
	buildkit_mb_avg     INTEGER NOT NULL DEFAULT 0,
	ingress_mb_avg      INTEGER NOT NULL DEFAULT 0,
	proxies_mb_avg      INTEGER NOT NULL DEFAULT 0,
	registry_mb_avg     INTEGER NOT NULL DEFAULT 0,
	agent_mb_avg        INTEGER NOT NULL DEFAULT 0,
	panel_mb_avg        INTEGER NOT NULL DEFAULT 0,
	system_other_mb_avg INTEGER NOT NULL DEFAULT 0,
	headscale_mb_avg    INTEGER,
	sample_count        INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (node_id, hour_utc)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_node_metrics_1h_hour ON node_metrics_1h(hour_utc);

CREATE TABLE IF NOT EXISTS dirty_days (
	dataset TEXT NOT NULL,
	day_utc INTEGER NOT NULL,
	PRIMARY KEY (dataset, day_utc)
) WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS dirty_hours (
	dataset  TEXT NOT NULL,
	hour_utc INTEGER NOT NULL,
	PRIMARY KEY (dataset, hour_utc)
) WITHOUT ROWID;
`
	if _, err := db.ExecContext(ctx, ddl); err != nil {
		return err
	}
	return addColumns(ctx, db,
		newColumn{"node_metrics_1m", "headscale_mb", "INTEGER"},
		newColumn{"node_metrics_1h", "headscale_mb_avg", "INTEGER"})
}

func initSystemYearSchema(ctx context.Context, db *sql.DB) error {
	const ddl = `
CREATE TABLE IF NOT EXISTS node_metrics_1d (
	node_id             TEXT NOT NULL,
	day_utc             INTEGER NOT NULL,
	detailed            INTEGER NOT NULL DEFAULT 0,
	mem_total_mb        INTEGER NOT NULL DEFAULT 0,
	mem_used_mb_avg     INTEGER NOT NULL DEFAULT 0,
	mem_used_mb_max     INTEGER NOT NULL DEFAULT 0,
	workloads_mb_avg    INTEGER NOT NULL DEFAULT 0,
	workloads_mb_max    INTEGER NOT NULL DEFAULT 0,
	buildkit_mb_avg     INTEGER NOT NULL DEFAULT 0,
	ingress_mb_avg      INTEGER NOT NULL DEFAULT 0,
	proxies_mb_avg      INTEGER NOT NULL DEFAULT 0,
	registry_mb_avg     INTEGER NOT NULL DEFAULT 0,
	agent_mb_avg        INTEGER NOT NULL DEFAULT 0,
	panel_mb_avg        INTEGER NOT NULL DEFAULT 0,
	system_other_mb_avg INTEGER NOT NULL DEFAULT 0,
	headscale_mb_avg    INTEGER,
	sample_count        INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (node_id, day_utc)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_node_metrics_1d_day ON node_metrics_1d(day_utc);
`
	if _, err := db.ExecContext(ctx, ddl); err != nil {
		return err
	}
	return addColumns(ctx, db, newColumn{"node_metrics_1d", "headscale_mb_avg", "INTEGER"})
}

func initOrgHotSchema(ctx context.Context, db *sql.DB) error {
	const ddl = `
CREATE TABLE IF NOT EXISTS rollup_watermarks (
	dataset      TEXT PRIMARY KEY,
	watermark_ts INTEGER NOT NULL,
	updated_at   INTEGER NOT NULL
) WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS dirty_days (
	dataset TEXT NOT NULL,
	day_utc INTEGER NOT NULL,
	PRIMARY KEY (dataset, day_utc)
) WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS dirty_hours (
	dataset  TEXT NOT NULL,
	hour_utc INTEGER NOT NULL,
	PRIMARY KEY (dataset, hour_utc)
) WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS metrics_1m (
	instance_id    TEXT NOT NULL,
	service_id     TEXT NOT NULL DEFAULT '',
	environment_id TEXT NOT NULL DEFAULT '',
	node_id        TEXT NOT NULL DEFAULT '',
	at             INTEGER NOT NULL,
	cpu_milli      INTEGER NOT NULL DEFAULT 0,
	memory_mb      INTEGER NOT NULL DEFAULT 0,
	net_rx_bytes   INTEGER NOT NULL DEFAULT 0,
	net_tx_bytes   INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (instance_id, at)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_metrics_1m_at ON metrics_1m(at);
CREATE INDEX IF NOT EXISTS idx_metrics_1m_svc_env_at ON metrics_1m(service_id, environment_id, at);

CREATE TABLE IF NOT EXISTS service_metrics_1h (
	service_id       TEXT NOT NULL,
	environment_id   TEXT NOT NULL,
	hour_utc         INTEGER NOT NULL,
	cpu_milli_avg    INTEGER NOT NULL DEFAULT 0,
	cpu_milli_max    INTEGER NOT NULL DEFAULT 0,
	memory_mb_avg    INTEGER NOT NULL DEFAULT 0,
	memory_mb_max    INTEGER NOT NULL DEFAULT 0,
	net_rx_bytes     INTEGER NOT NULL DEFAULT 0,
	net_tx_bytes     INTEGER NOT NULL DEFAULT 0,
	replicas_avg_x10 INTEGER NOT NULL DEFAULT 0,
	replicas_max     INTEGER NOT NULL DEFAULT 0,
	sample_count     INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (service_id, environment_id, hour_utc)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_service_metrics_1h_hour ON service_metrics_1h(hour_utc);

CREATE TABLE IF NOT EXISTS http_metrics_1m (
	service_id     TEXT NOT NULL,
	environment_id TEXT NOT NULL,
	node_id        TEXT NOT NULL,
	router         TEXT NOT NULL,
	at             INTEGER NOT NULL,
	last_sample    INTEGER NOT NULL,
	seconds        REAL NOT NULL CHECK(seconds > 0),
	statuses       TEXT NOT NULL,
	PRIMARY KEY (service_id, environment_id, at, node_id, router)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_http_metrics_1m_at ON http_metrics_1m(at);

CREATE TABLE IF NOT EXISTS http_metrics_1h (
	service_id     TEXT NOT NULL,
	environment_id TEXT NOT NULL,
	hour_utc       INTEGER NOT NULL,
	requests       INTEGER NOT NULL DEFAULT 0,
	peak_qps       REAL NOT NULL DEFAULT 0,
	avg_qps        REAL NOT NULL DEFAULT 0,
	status_2xx     INTEGER NOT NULL DEFAULT 0,
	status_3xx     INTEGER NOT NULL DEFAULT 0,
	status_4xx     INTEGER NOT NULL DEFAULT 0,
	status_5xx     INTEGER NOT NULL DEFAULT 0,
	statuses_json  TEXT NOT NULL DEFAULT '{}',
	PRIMARY KEY (service_id, environment_id, hour_utc)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_http_metrics_1h_hour ON http_metrics_1h(hour_utc);

CREATE TABLE IF NOT EXISTS edge_traffic_hourly (
	service_id                TEXT NOT NULL,
	environment_id            TEXT NOT NULL,
	hour_unix                 INTEGER NOT NULL,
	requests                  INTEGER NOT NULL DEFAULT 0,
	pages                     INTEGER NOT NULL DEFAULT 0,
	errors                    INTEGER NOT NULL DEFAULT 0,
	bytes                     INTEGER NOT NULL DEFAULT 0,
	status_2xx                INTEGER NOT NULL DEFAULT 0,
	status_3xx                INTEGER NOT NULL DEFAULT 0,
	status_4xx                INTEGER NOT NULL DEFAULT 0,
	status_5xx                INTEGER NOT NULL DEFAULT 0,
	api_requests              INTEGER NOT NULL DEFAULT 0,
	bot_requests              INTEGER NOT NULL DEFAULT 0,
	monitor_requests          INTEGER NOT NULL DEFAULT 0,
	prefetch_requests         INTEGER NOT NULL DEFAULT 0,
	asset_requests            INTEGER NOT NULL DEFAULT 0,
	asset_bytes               INTEGER NOT NULL DEFAULT 0,
	probe_requests            INTEGER NOT NULL DEFAULT 0,
	visitor_hll               BLOB NOT NULL,
	top_pages_json            TEXT NOT NULL DEFAULT '[]',
	top_pages_other           INTEGER NOT NULL DEFAULT 0,
	broken_links_json         TEXT NOT NULL DEFAULT '[]',
	broken_links_other        INTEGER NOT NULL DEFAULT 0,
	top_referrers_json        TEXT NOT NULL DEFAULT '[]',
	top_referrers_other       INTEGER NOT NULL DEFAULT 0,
	status_codes_json         TEXT NOT NULL DEFAULT '[]',
	status_codes_other        INTEGER NOT NULL DEFAULT 0,
	top_probes_json           TEXT NOT NULL DEFAULT '[]',
	top_probes_other          INTEGER NOT NULL DEFAULT 0,
	top_assets_json           TEXT NOT NULL DEFAULT '[]',
	top_assets_other_requests INTEGER NOT NULL DEFAULT 0,
	top_assets_other_bytes    INTEGER NOT NULL DEFAULT 0,
	ingress_nodes_json        TEXT NOT NULL DEFAULT '[]',
	PRIMARY KEY (service_id, environment_id, hour_unix)
);
CREATE INDEX IF NOT EXISTS idx_edge_traffic_hourly_hour ON edge_traffic_hourly(hour_unix);

CREATE TABLE IF NOT EXISTS waf_events (
	id             TEXT PRIMARY KEY,
	project_id     TEXT NOT NULL,
	environment_id TEXT NOT NULL,
	service_id     TEXT NOT NULL,
	at             INTEGER NOT NULL,
	action         TEXT NOT NULL,
	request_id     TEXT NOT NULL DEFAULT '',
	event          BLOB NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_waf_events_proj_id ON waf_events(project_id, id DESC);
CREATE INDEX IF NOT EXISTS idx_waf_events_proj_action ON waf_events(project_id, action);
CREATE INDEX IF NOT EXISTS idx_waf_events_proj_at ON waf_events(project_id, at);
CREATE INDEX IF NOT EXISTS idx_waf_events_svc ON waf_events(service_id);
CREATE INDEX IF NOT EXISTS idx_waf_events_at ON waf_events(at);
`
	_, err := db.ExecContext(ctx, ddl)
	return err
}

func initOrgYearSchema(ctx context.Context, db *sql.DB) error {
	const ddl = `
CREATE TABLE IF NOT EXISTS edge_traffic_daily (
	service_id                TEXT NOT NULL,
	environment_id            TEXT NOT NULL,
	day_utc                   INTEGER NOT NULL,
	requests                  INTEGER NOT NULL DEFAULT 0,
	pages                     INTEGER NOT NULL DEFAULT 0,
	errors                    INTEGER NOT NULL DEFAULT 0,
	bytes                     INTEGER NOT NULL DEFAULT 0,
	status_2xx                INTEGER NOT NULL DEFAULT 0,
	status_3xx                INTEGER NOT NULL DEFAULT 0,
	status_4xx                INTEGER NOT NULL DEFAULT 0,
	status_5xx                INTEGER NOT NULL DEFAULT 0,
	api_requests              INTEGER NOT NULL DEFAULT 0,
	bot_requests              INTEGER NOT NULL DEFAULT 0,
	monitor_requests          INTEGER NOT NULL DEFAULT 0,
	prefetch_requests         INTEGER NOT NULL DEFAULT 0,
	asset_requests            INTEGER NOT NULL DEFAULT 0,
	asset_bytes               INTEGER NOT NULL DEFAULT 0,
	probe_requests            INTEGER NOT NULL DEFAULT 0,
	visitor_hll               BLOB NOT NULL,
	top_pages_json            TEXT NOT NULL DEFAULT '[]',
	top_pages_other           INTEGER NOT NULL DEFAULT 0,
	broken_links_json         TEXT NOT NULL DEFAULT '[]',
	broken_links_other        INTEGER NOT NULL DEFAULT 0,
	top_referrers_json        TEXT NOT NULL DEFAULT '[]',
	top_referrers_other       INTEGER NOT NULL DEFAULT 0,
	status_codes_json         TEXT NOT NULL DEFAULT '[]',
	status_codes_other        INTEGER NOT NULL DEFAULT 0,
	top_probes_json           TEXT NOT NULL DEFAULT '[]',
	top_probes_other          INTEGER NOT NULL DEFAULT 0,
	top_assets_json           TEXT NOT NULL DEFAULT '[]',
	top_assets_other_requests INTEGER NOT NULL DEFAULT 0,
	top_assets_other_bytes    INTEGER NOT NULL DEFAULT 0,
	ingress_nodes_json        TEXT NOT NULL DEFAULT '[]',
	PRIMARY KEY (service_id, environment_id, day_utc)
);
CREATE INDEX IF NOT EXISTS idx_edge_traffic_daily_day ON edge_traffic_daily(day_utc);

CREATE TABLE IF NOT EXISTS service_metrics_1d (
	service_id       TEXT NOT NULL,
	environment_id   TEXT NOT NULL,
	day_utc          INTEGER NOT NULL,
	cpu_milli_avg    INTEGER NOT NULL DEFAULT 0,
	cpu_milli_max    INTEGER NOT NULL DEFAULT 0,
	memory_mb_avg    INTEGER NOT NULL DEFAULT 0,
	memory_mb_max    INTEGER NOT NULL DEFAULT 0,
	net_rx_bytes     INTEGER NOT NULL DEFAULT 0,
	net_tx_bytes     INTEGER NOT NULL DEFAULT 0,
	replicas_avg_x10 INTEGER NOT NULL DEFAULT 0,
	replicas_max     INTEGER NOT NULL DEFAULT 0,
	sample_count     INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (service_id, environment_id, day_utc)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_service_metrics_1d_day ON service_metrics_1d(day_utc);

CREATE TABLE IF NOT EXISTS http_metrics_1d (
	service_id     TEXT NOT NULL,
	environment_id TEXT NOT NULL,
	day_utc        INTEGER NOT NULL,
	requests       INTEGER NOT NULL DEFAULT 0,
	peak_qps       REAL NOT NULL DEFAULT 0,
	avg_qps        REAL NOT NULL DEFAULT 0,
	status_2xx     INTEGER NOT NULL DEFAULT 0,
	status_3xx     INTEGER NOT NULL DEFAULT 0,
	status_4xx     INTEGER NOT NULL DEFAULT 0,
	status_5xx     INTEGER NOT NULL DEFAULT 0,
	statuses_json  TEXT NOT NULL DEFAULT '{}',
	PRIMARY KEY (service_id, environment_id, day_utc)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_http_metrics_1d_day ON http_metrics_1d(day_utc);

CREATE TABLE IF NOT EXISTS waf_daily_stats (
	project_id     TEXT NOT NULL,
	service_id     TEXT NOT NULL,
	environment_id TEXT NOT NULL,
	day_utc        INTEGER NOT NULL,
	action         TEXT NOT NULL,
	rule_id        INTEGER NOT NULL DEFAULT 0,
	count          INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (project_id, service_id, environment_id, day_utc, action, rule_id)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_waf_daily_stats_proj_day ON waf_daily_stats(project_id, day_utc);
CREATE INDEX IF NOT EXISTS idx_waf_daily_stats_svc ON waf_daily_stats(service_id);
`
	_, err := db.ExecContext(ctx, ddl)
	return err
}
