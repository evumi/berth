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
	{name: "database members", use: "Replicated database members", method: "GET", path: svcP + "/members", scope: "services:read", query: []qparam{envQuery}},
	{name: "database browse", use: "Browse a table or collection (scope databases:read)", method: "POST", path: svcP + "/data", scope: "databases:read", emptyObject: true, query: []qparam{envQuery},
		body: []field{str("collection", "collection", "Table or collection"), str("schema", "schema", "Schema"), num("offset", "offset", "Row offset"), str("cursor", "cursor", "Page cursor")}},
	{name: "database query", use: "Run one SQL statement (scope databases:query)", method: "POST", path: svcP + "/query", scope: "databases:query", query: []qparam{envQuery},
		body: []field{req("sql", "sql", "SQL text"), str("mode", "mode", "read (default) or write"), boolean("confirm-write", "confirm_write", "Required with --mode write")}},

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
	{name: "kv list", use: "Keys of an environment (no values)", method: "GET", path: penvP + "/kv", scope: "databases:read", query: []qparam{q("prefix", "prefix", "Key prefix"), q("cursor", "cursor", "Page cursor"), q("limit", "limit", "1-1000")}},
	{name: "kv get", use: "A string key's value", method: "GET", path: penvP + "/kv/{key}", scope: "databases:read", escaped: []string{"key"}},
	{name: "kv set", use: "Write a string key", method: "PUT", path: penvP + "/kv/{key}", scope: "databases:query", escaped: []string{"key"},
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
	{name: "kv delete", use: "Delete a key", method: "DELETE", path: penvP + "/kv/{key}", scope: "databases:query", escaped: []string{"key"}},

	// ---- capabilities ----
	{name: "capability list", use: "Project capabilities and the Valkey state", method: "GET", path: projP + "/capabilities", scope: "capabilities:read", aliases: []string{"capability get"}},
	{name: "capability set", use: "Turn a capability on or off", method: "PUT", path: projP + "/capabilities/{capability}", scope: "capabilities:write",
		body: []field{boolean("enabled", "enabled", "true or false"), str("confirm", "confirm", "Project name, required to turn the last Valkey capability off")},
		before: func(in *invocation) error {
			if !in.set["enabled"] {
				return errors.New("--enabled or --enabled=false is required")
			}
			return nil
		}},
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
