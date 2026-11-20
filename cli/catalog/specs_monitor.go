package catalog

var monitorSpecs = []*spec{
	// ---- alerts ----
	{name: "alert kinds", use: "Alert kinds with their threshold, window and request bounds", method: "GET", path: orgP + "/alerts/kinds", scope: "org:read"},
	{name: "alert rules", use: "Alert rules: the organization's and project or service overrides", method: "GET", path: orgP + "/alerts/rules", scope: "org:read"},
	{name: "alert rule-create", use: "Override an alert for a project or service (owner; unset values copy the org rule)", method: "POST", path: orgP + "/alerts/rules", scope: "org:admin",
		body: append([]field{req("kind", "kind", "Alert kind (see alert kinds)"), str("scope-project", "project_id", "Project the override applies to"),
			str("scope-service", "service_id", "Service the override applies to"), str("scope-env", "environment_id", "Environment of --scope-service")}, alertRuleFields...)},
	{name: "alert rule-update", use: "Change an alert rule (owner; kind and scope never change)", method: "PATCH", path: orgP + "/alerts/rules/{rule}", scope: "org:admin",
		body: alertRuleFields, before: needsBody("one of --enabled, --threshold, --window-seconds, --min-requests or --repeat-seconds is required")},
	{name: "alert rule-delete", use: "Delete an alert override (owner; built-in rules stay)", method: "DELETE", path: orgP + "/alerts/rules/{rule}", scope: "org:admin"},
	{name: "alert incidents", use: "Alert incidents, newest first", method: "GET", path: orgP + "/alerts/incidents", scope: "org:read",
		query: []qparam{q("state", "state", "firing or resolved"), q("limit", "limit", "1-200 (default 50)"), q("before", "before", "The previous page's next")}},

	// ---- uptime monitors ----
	{name: "uptime list", use: "Uptime monitors of the organization", method: "GET", path: orgP + "/uptime/monitors", scope: "org:read"},
	{name: "uptime get", use: "A monitor with its newest 50 checks", method: "GET", path: orgP + "/uptime/monitors/{monitor}", scope: "org:read"},
	{name: "uptime create", use: "Create an uptime monitor (at most 50 per organization)", method: "POST", path: orgP + "/uptime/monitors", scope: "services:write", dataFile: true,
		body: append([]field{req("url", "url", "URL to check")}, uptimeFields...)},
	{name: "uptime update", use: "Change an uptime monitor", method: "PATCH", path: orgP + "/uptime/monitors/{monitor}", scope: "services:write", dataFile: true,
		body: append([]field{str("url", "url", "URL to check")}, uptimeFields...), before: needsBody("a monitor field or --data-file is required")},
	{name: "uptime delete", use: "Delete an uptime monitor and its checks", method: "DELETE", path: orgP + "/uptime/monitors/{monitor}", scope: "services:write"},
	{name: "uptime service", use: "Monitors linked to a service or checking one of its domains", method: "GET", path: svcP + "/uptime", scope: "services:read", query: []qparam{envQuery}},
	{name: "uptime service-add", use: "Monitor https://<domain>/ of one of the service's production domains", method: "POST", path: svcP + "/uptime", scope: "services:write",
		body: []field{req("domain", "domain_id", "Domain ID")}},

	// ---- log drains ----
	{name: "log-drain list", use: "Log drains of the organization", method: "GET", path: orgP + "/log-drains", scope: "org:admin"},
	{name: "log-drain get", use: "A log drain (header values are never returned)", method: "GET", path: orgP + "/log-drains/{drain}", scope: "org:admin"},
	{name: "log-drain create", use: "Create a log drain (owner; put credentials in headers, prefer --data-file)", method: "POST", path: orgP + "/log-drains", scope: "org:admin", dataFile: true,
		body: logDrainFields},
	{name: "log-drain update", use: "Replace a log drain's configuration (owner): headers left out are removed (one without value keeps its saved value), no --projects means every project", method: "PUT", path: orgP + "/log-drains/{drain}", scope: "org:admin", dataFile: true,
		body: logDrainUpdateFields},
	{name: "log-drain delete", use: "Delete a log drain (owner)", method: "DELETE", path: orgP + "/log-drains/{drain}", scope: "org:admin"},
	{name: "log-drain test", use: "Send one test record now (owner)", method: "POST", path: orgP + "/log-drains/{drain}/test", scope: "org:admin"},
}

var alertRuleFields = []field{boolean("enabled", "enabled", "Rule on or off"), raw("threshold", "threshold", "Threshold (a number)"),
	num("window-seconds", "window_seconds", "Evaluation window"), num("min-requests", "min_requests", "Requests needed in the window"),
	num("repeat-seconds", "repeat_seconds", "Notify again after this long while firing")}

var uptimeFields = []field{str("name", "name", "Name"), str("method", "method", "GET (default) or HEAD"),
	num("interval-seconds", "interval_seconds", "30, 60 (default) or 300"), num("timeout-seconds", "timeout_seconds", "1-30, below the interval (default 10)"),
	num("status-min", "status_min", "Lowest healthy status (default 200)"), num("status-max", "status_max", "Highest healthy status (default 399)"),
	str("keyword", "keyword", "Text the body must contain (GET only)"), num("failures-before-alert", "failures_before_alert", "1-10 (default 3)"),
	boolean("enabled", "enabled", "Check on or off"), str("link-service", "service_id", "Service the monitor belongs to"), str("link-env", "environment_id", "Environment of --link-service")}

var logDrainFields = []field{str("name", "name", "Name"), str("protocol", "protocol", "http (default) or grpc"), str("endpoint", "endpoint", "https:// OTLP endpoint"),
	raw("headers", "headers", "JSON list [{name, value}] (credentials; prefer --data-file)"), list("projects", "project_ids", "Project IDs, comma-separated (empty: every project)"),
	boolean("include-build-logs", "include_build_logs", "Also export deployment logs"), boolean("enabled", "enabled", "Export on or off (default on)")}

// logDrainUpdateFields: the PUT replaces the drain, so the fields whose absence removes
// something (the credentials in headers) or breaks it must be sent again.
var logDrainUpdateFields = func() []field {
	out := append([]field(nil), logDrainFields...)
	for i := range out {
		switch out[i].flag {
		case "name", "endpoint", "headers":
			out[i].required = true
		}
	}
	return out
}()
