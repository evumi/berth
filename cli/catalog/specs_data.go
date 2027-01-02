package catalog

import (
	"errors"
	"fmt"
)

var dataSpecs = []*spec{
	// ---- databases ----
	{name: "database catalog", use: "Engines and versions a database service can be created with (service create --database-kind)", method: "GET", path: "/database-catalog", scope: "projects:read"},
	{name: "database shared", use: "The organization's databases other projects may link (names only, never credentials)", method: "GET", path: orgP + "/shared-databases", scope: "services:read",
		query: []qparam{q("exclude-project", "project", "Leave out this project's own databases")}},
	{name: "database connection", use: "Connection metadata (no credentials)", method: "GET", path: svcP + "/connection", scope: "services:read", query: []qparam{envQuery}},
	{name: "database reveal", use: "Reveal the database credentials (scope secrets:reveal; audited)", method: "POST", path: svcP + "/connection/reveal", scope: "secrets:reveal", query: []qparam{envQuery}},
	{name: "database external-access", use: "Set external access", method: "PUT", path: svcP + "/external-access", scope: "services:write",
		body: []field{boolean("enabled", "enabled", "Enable external access"), num("port", "port", "Host port (0 = auto)"), list("allow-cidrs", "allow_cidrs", "Allowed CIDRs (comma-separated)"), boolean("tls", "tls", "Require TLS"),
			str("tls-issuer", "tls_issuer", "self_signed (default) or platform; absent keeps the saved value")},
		before: func(in *invocation) error {
			if !in.set["enabled"] {
				return errors.New("--enabled or --enabled=false is required")
			}
			if v, ok := in.body["tls_issuer"].(string); ok && v != "self_signed" && v != "platform" {
				return errors.New("--tls-issuer must be self_signed or platform")
			}
			return nil
		}},
	{name: "database ca", use: "Public TLS certificate of external access (PEM); 404 publicly_trusted when tls_issuer is platform (no CA to pin)", method: "GET", path: svcP + "/external-access/ca.pem", scope: "services:read", out: OutText},
	{name: "database external-dns-check", use: "Compare the platform hostname's DNS answer with the database's node (tls_issuer: platform only)", method: "POST", path: svcP + "/external-access/dns-check", scope: "services:write"},
	{name: "database external-ingress", use: "Multi-ingress state: selected nodes, their listener state and the nodes a platform admin authorized", method: "GET", path: svcP + "/external-access/ingress", scope: "services:read"},
	{name: "database external-ingress-set", use: "Turn multi-ingress on or off and set its ingress nodes (platform certificate; PostgreSQL and Redis; DNS prefers them in this order)", method: "PUT", path: svcP + "/external-access/ingress", scope: "services:write",
		body: []field{boolean("enabled", "enabled", "Enable multi-ingress"), list("nodes", "nodes", "Ingress node IDs in preference order (comma-separated)")},
		before: func(in *invocation) error {
			if !in.set["enabled"] {
				return errors.New("--enabled or --enabled=false is required")
			}
			return nil
		}},
	{name: "database members", use: "Replicated database members", method: "GET", path: svcP + "/members", scope: "services:read", query: []qparam{envQuery}},
	{name: "database imports", use: "Imports of a database, newest first", method: "GET", path: svcP + "/imports", scope: "databases:read", query: []qparam{q("limit", "limit", "Default 20")}},
	{name: "database import", use: "An import with its live progress", method: "GET", path: svcP + "/imports/{import}", scope: "databases:read"},
	{name: "database import-url", use: "Stage a dump the panel downloads from an http(s) URL (owner; file uploads go through the web UI)", method: "POST", path: svcP + "/imports", scope: "databases:query",
		body: []field{req("url", "url", "http(s) URL of the dump"), str("env", "environment_id", "Environment ID (default production)"),
			str("header-name", "header_name", "Request header for the first request (default Authorization)"),
			str("header-value", "header_value", "Its value, never stored (prefer --header-value-file)"), file("header-value-file", "_.header-value-file", "Read the header value from a file (- for stdin)")},
		before: func(in *invocation) error {
			if err := fromFiles(fileFlag{"header-value-file", "header-value", "header_value"})(in); err != nil {
				return err
			}
			in.body["source"] = "url"
			return nil
		}},
	{name: "database import-start", use: "Apply a ready import to the database (owner)", method: "POST", path: svcP + "/imports/{import}/start", scope: "databases:query", emptyObject: true,
		body: []field{str("format", "format", "Override the detected format"), boolean("clean", "options.clean", "Drop objects before restoring (PostgreSQL archives, MongoDB)"),
			boolean("no-owner", "options.no_owner", "PostgreSQL archives: skip ownership"), boolean("no-privileges", "options.no_privileges", "PostgreSQL archives: skip grants"),
			str("schema", "options.schema", "PostgreSQL archives: restore only this schema"), str("database", "options.database", "PostgreSQL or MySQL database (default the service's)"),
			boolean("disable-foreign-keys", "options.disable_foreign_keys", "MySQL: disable foreign key checks"), boolean("backup-first", "options.backup_first", "Back up first and import only after it succeeded")}},
	{name: "database import-cancel", use: "Discard a staged import or stop a running one (owner)", method: "POST", path: svcP + "/imports/{import}/cancel", scope: "databases:query"},
	{name: "database pitr", use: "Point-in-time recovery (PostgreSQL): status, restorable ranges, gaps, base backups and restores", method: "GET", path: svcP + "/pitr", scope: "services:read", query: []qparam{envQuery}},
	{name: "database pitr-enable", use: "Turn point-in-time recovery on, or change its window (owner; starts the archiver and a first base backup)", method: "PUT", path: svcP + "/pitr", scope: "services:write", emptyObject: true,
		body: []field{num("window-days", "window_days", "How many days back a restore can reach (default 7)"), str("env", "environment_id", "Environment ID (default production)")}},
	{name: "database pitr-disable", use: "Turn point-in-time recovery off and drop its replication slot (owner; the stored archive is kept)", method: "DELETE", path: svcP + "/pitr", scope: "services:write", query: []qparam{envQuery}},
	{name: "database pitr-base-backup", use: "Take a base backup now", method: "POST", path: svcP + "/pitr/base-backups", scope: "services:write", query: []qparam{envQuery}},
	{name: "database pitr-restore", use: "Restore the database to a point in time as a NEW database service (owner); the source is never changed", method: "POST", path: svcP + "/pitr/restore", scope: "services:write",
		body: []field{req("target-time", "target_time", "The moment to restore to, RFC 3339 (must be inside a range of `database pitr`)"), str("name", "name", "Name of the new database (default <name>-restore-<time>)"),
			str("env", "environment_id", "Environment ID (default production)")}},
	{name: "database pitr-restore-get", use: "A point-in-time restore with its progress", method: "GET", path: svcP + "/pitr/restores/{restore}", scope: "services:read"},
	{name: "database browse", use: "Browse a table or collection (scope databases:read)", method: "POST", path: svcP + "/data", scope: "databases:read", emptyObject: true, query: []qparam{envQuery},
		body: []field{str("collection", "collection", "Table or collection"), str("schema", "schema", "Schema"), num("offset", "offset", "Row offset"), str("cursor", "cursor", "Page cursor"),
			str("database", "database", "Another database of the instance, or a Redis index (default: the instance's own)")}},
	{name: "database names", use: "Databases of the instance that browse and query can open (scope databases:read)", method: "GET", path: svcP + "/data/databases", scope: "databases:read", query: []qparam{envQuery}},
	{name: "database query", use: "Run one SQL statement (scope databases:query)", method: "POST", path: svcP + "/query", scope: "databases:query", query: []qparam{envQuery},
		body: []field{req("sql", "sql", "SQL text"), str("mode", "mode", "read (default) or write"), boolean("confirm-write", "confirm_write", "Required with --mode write"),
			str("database", "database", "Another database of the instance (default: the instance's own)")}},

	// ---- cron ----
	{name: "cron jobs", use: "Jobs that apply to an environment", method: "GET", path: projP + "/cron/jobs", scope: "services:read", query: []qparam{envQuery}},
	{name: "cron create", use: "Create a job", method: "POST", path: projP + "/cron/jobs", scope: "services:write", dataFile: true,
		body: []field{str("service", "service_id", "Service ID (or BERTH_SERVICE)"), str("name", "name", "Job name"), str("schedule", "schedule", "5-field cron expression (UTC) or @daily ..."),
			list("command", "_.command", "Command argv (comma-separated); sets a command target"), str("path", "_.path", "HTTP path; sets an http target"), str("http-method", "_.http-method", "GET or POST (default POST)"),
			num("timeout-seconds", "timeout_seconds", "Timeout"), boolean("previews", "previews", "Also run in previews"), boolean("enabled", "enabled", "Enabled")},
		before: cronTarget},
	{name: "cron update", use: "Change a job", method: "PATCH", path: projP + "/cron/jobs/{job}", scope: "services:write", dataFile: true,
		body: []field{str("name", "name", "Job name"), str("schedule", "schedule", "Schedule"), list("command", "_.command", "Command argv"), str("path", "_.path", "HTTP path"), str("http-method", "_.http-method", "GET or POST"),
			num("timeout-seconds", "timeout_seconds", "Timeout"), boolean("previews", "previews", "Also run in previews"), boolean("enabled", "enabled", "Enabled")},
		before: cronTarget},
	{name: "cron delete", use: "Delete a job with its runs", method: "DELETE", path: projP + "/cron/jobs/{job}", scope: "services:write"},
	{name: "cron run", use: "Run a job now", method: "POST", path: projP + "/cron/jobs/{job}/run", scope: "services:write", emptyObject: true, body: []field{str("env", "environment_id", "Environment (default production)")}},
	{name: "cron runs", use: "Runs of a job, newest first", method: "GET", path: projP + "/cron/jobs/{job}/runs", scope: "services:read", query: []qparam{envQuery, q("limit", "limit", "1-50")}},
	{name: "cron run-get", use: "One run", method: "GET", path: projP + "/cron/runs/{run}", scope: "services:read"},
	{name: "cron run-log", use: "A run's output (text)", method: "GET", path: projP + "/cron/runs/{run}/log", scope: "logs:read", out: OutText},
	{name: "cron run-cancel", use: "Cancel a queued or running run", method: "POST", path: projP + "/cron/runs/{run}/cancel", scope: "services:write"},
	{name: "cron schedule", use: "Next times of a schedule expression", method: "GET", path: projP + "/cron/schedule", scope: "services:read", query: []qparam{q("expr", "expr", "Schedule expression"), q("count", "count", "1-10")}},

	// ---- kv ----
	{name: "kv list", use: "Keys of an environment (no values)", method: "GET", path: penvP + "/kv", scope: "databases:read", query: []qparam{q("prefix", "prefix", "Key prefix"), q("cursor", "cursor", "Page cursor"), q("limit", "limit", "1-1000"), regionQuery}},
	{name: "kv get", use: "A string key's value", method: "GET", path: penvP + "/kv/{key}", scope: "databases:read", escaped: []string{"key"}, query: []qparam{regionQuery}},
	{name: "kv set", use: "Write a string key", method: "PUT", path: penvP + "/kv/{key}", scope: "databases:query", escaped: []string{"key"}, query: []qparam{regionQuery},
		body: []field{req("value", "value", "Value"), str("encoding", "encoding", "utf8 (default) or base64"), num("ttl-seconds", "ttl_seconds", "TTL (0 = none)")},
		before: func(in *invocation) error {
			if in.body["encoding"] == nil {
				in.body["encoding"] = "utf8"
			}
			if in.body["ttl_seconds"] == nil {
				in.body["ttl_seconds"] = 0
			}
			return nil
		}},
	{name: "kv delete", use: "Delete a key", method: "DELETE", path: penvP + "/kv/{key}", scope: "databases:query", escaped: []string{"key"}, query: []qparam{regionQuery}},

	// ---- capabilities ----
	{name: "capability list", use: "Project capabilities and the Valkey state", method: "GET", path: projP + "/capabilities", scope: "capabilities:read", aliases: []string{"capability get"}},
	{name: "capability valkey-members", use: "Run the project Valkey with 1, 3 or 5 members (owner; queues its deployment)", method: "PUT", path: projP + "/capabilities/valkey/members", scope: "capabilities:write",
		body: []field{{flag: "members", key: "members", usage: "1, 3 or 5", kind: KindInt, required: true}, str("region", "region", "Cell of a regional KV store (default: the home cell)")}},
	{name: "capability valkey-mode", use: "Run the project Valkey as one Valkey (single) or one per region (regional; owner; cells are created in the background)", method: "PUT", path: projP + "/capabilities/valkey/mode", scope: "capabilities:write",
		body: []field{req("mode", "mode", "single or regional"), list("regions", "regions", "Regional: the regions, comma-separated, home region included (2 to 4)"),
			num("members-per-cell", "members_per_cell", "Members of each new cell: 1 (default), 3 or 5"), str("confirm", "confirm", "Project name, required when the change deletes cells' data")}},
	{name: "capability valkey-regions", use: "Deployment regions of the project Valkey (owner)", method: "PUT", path: projP + "/capabilities/valkey/regions", scope: "capabilities:write",
		body: []field{{flag: "regions", key: "deployment_regions", usage: "Regions, comma-separated (\"\" = automatic)", kind: KindList, required: true}}},
	{name: "capability set", use: "Turn a capability on or off", method: "PUT", path: projP + "/capabilities/{capability}", scope: "capabilities:write",
		body:   []field{boolean("enabled", "enabled", "true or false"), str("confirm", "confirm", "Project name, required to turn the last Valkey capability off")},
		before: needsBool("enabled")},
	{name: "capability reset-preview", use: "Delete the shared preview data of a capability (owner)", method: "POST", path: projP + "/capabilities/{capability}/reset-preview", scope: "capabilities:reset",
		body:   []field{req("confirm", "confirm", "Exact project name")},
		before: func(in *invocation) error { in.body["scope"] = "preview"; return nil }},
}

// cronTarget builds target from --command / --path / --http-method.
func cronTarget(in *invocation) error {
	// The scratch key "_" collects command, path and http-method; take them apart.
	scratch, _ := in.body["_"].(map[string]any)
	delete(in.body, "_")
	command, hasCommand := scratch["command"]
	path, hasPath := scratch["path"]
	method, _ := scratch["http-method"].(string)
	switch {
	case hasCommand && hasPath:
		return errors.New("--command and --path are exclusive")
	case hasCommand:
		in.body["target"] = map[string]any{"kind": "command", "command": command}
	case hasPath:
		if method == "" {
			method = "POST"
		}
		in.body["target"] = map[string]any{"kind": "http", "method": method, "path": path}
	case method != "":
		return errors.New("--http-method needs --path")
	}
	if in.spec.method == "POST" {
		for _, k := range []string{"service_id", "name", "schedule", "target"} {
			if in.body[k] == nil {
				return fmt.Errorf("--%s is required", map[string]string{"service_id": "service", "name": "name", "schedule": "schedule", "target": "command or --path"}[k])
			}
		}
	}
	return nil
}
