CREATE TABLE alert_rules (
 id TEXT PRIMARY KEY,
 org_id TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
 kind TEXT NOT NULL,
 project_id TEXT NOT NULL DEFAULT '',
 service_id TEXT NOT NULL DEFAULT '',
 environment_id TEXT NOT NULL DEFAULT '',
 enabled INTEGER NOT NULL,
 builtin INTEGER NOT NULL DEFAULT 0,
 threshold REAL NOT NULL DEFAULT 0,
 window_seconds INTEGER NOT NULL DEFAULT 0,
 min_requests INTEGER NOT NULL DEFAULT 0,
 repeat_seconds INTEGER NOT NULL DEFAULT 0,
 created_at INTEGER NOT NULL,
 updated_at INTEGER NOT NULL
);
CREATE UNIQUE INDEX alert_rules_scope ON alert_rules(org_id, kind, project_id, service_id, environment_id);

CREATE TABLE alert_incidents (
 id TEXT PRIMARY KEY,
 org_id TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
 rule_id TEXT NOT NULL,
 kind TEXT NOT NULL,
 target_key TEXT NOT NULL,
 target_name TEXT NOT NULL,
 project_id TEXT NOT NULL DEFAULT '',
 service_id TEXT NOT NULL DEFAULT '',
 environment_id TEXT NOT NULL DEFAULT '',
 node_id TEXT NOT NULL DEFAULT '',
 monitor_id TEXT NOT NULL DEFAULT '',
 state TEXT NOT NULL,
 started_at INTEGER NOT NULL,
 resolved_at INTEGER NOT NULL DEFAULT 0,
 notified_at INTEGER NOT NULL DEFAULT 0,
 value REAL NOT NULL DEFAULT 0,
 threshold REAL NOT NULL DEFAULT 0
);
CREATE UNIQUE INDEX alert_incidents_open ON alert_incidents(org_id, kind, target_key) WHERE state = 'firing';
CREATE INDEX alert_incidents_org ON alert_incidents(org_id, started_at);
CREATE INDEX alert_incidents_resolved ON alert_incidents(resolved_at) WHERE state = 'resolved';

CREATE TABLE uptime_monitors (
 id TEXT PRIMARY KEY,
 org_id TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
 name TEXT NOT NULL,
 url TEXT NOT NULL,
 method TEXT NOT NULL,
 interval_seconds INTEGER NOT NULL,
 timeout_seconds INTEGER NOT NULL,
 status_min INTEGER NOT NULL,
 status_max INTEGER NOT NULL,
 keyword TEXT NOT NULL DEFAULT '',
 failures_before_alert INTEGER NOT NULL,
 enabled INTEGER NOT NULL,
 service_id TEXT NOT NULL DEFAULT '',
 environment_id TEXT NOT NULL DEFAULT '',
 status TEXT NOT NULL DEFAULT '',
 consecutive_failures INTEGER NOT NULL DEFAULT 0,
 last_checked_at INTEGER NOT NULL DEFAULT 0,
 last_status_code INTEGER NOT NULL DEFAULT 0,
 last_latency_ms INTEGER NOT NULL DEFAULT 0,
 last_error TEXT NOT NULL DEFAULT '',
 created_by TEXT NOT NULL DEFAULT '',
 created_at INTEGER NOT NULL,
 updated_at INTEGER NOT NULL
);
CREATE UNIQUE INDEX uptime_monitors_url ON uptime_monitors(org_id, url);

CREATE TABLE uptime_checks (
 org_id TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
 monitor_id TEXT NOT NULL REFERENCES uptime_monitors(id) ON DELETE CASCADE,
 at INTEGER NOT NULL,
 ok INTEGER NOT NULL,
 status_code INTEGER NOT NULL DEFAULT 0,
 latency_ms INTEGER NOT NULL DEFAULT 0,
 error_class TEXT NOT NULL DEFAULT '',
 PRIMARY KEY(monitor_id, at)
) WITHOUT ROWID;
CREATE INDEX uptime_checks_at ON uptime_checks(at);

-- Scoped rules go with what they scope; monitors only lose their link (the URL still works).
CREATE TRIGGER alert_project_cleanup AFTER DELETE ON projects BEGIN
 DELETE FROM alert_rules WHERE org_id=OLD.org_id AND project_id=OLD.id;
END;
CREATE TRIGGER alert_service_cleanup AFTER DELETE ON services BEGIN
 DELETE FROM alert_rules WHERE org_id=OLD.org_id AND service_id=OLD.id;
 UPDATE uptime_monitors SET service_id='', environment_id='' WHERE org_id=OLD.org_id AND service_id=OLD.id;
END;
CREATE TRIGGER alert_environment_cleanup AFTER DELETE ON environments BEGIN
 DELETE FROM alert_rules WHERE org_id=OLD.org_id AND environment_id=OLD.id;
 UPDATE uptime_monitors SET service_id='', environment_id='' WHERE org_id=OLD.org_id AND environment_id=OLD.id;
END;
