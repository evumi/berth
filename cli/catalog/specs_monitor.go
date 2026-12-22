package catalog

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

var otelNow = time.Now

var otelEnvQuery = q("env", "environment_id", "Environment ID (default production; or BERTH_ENV)")

var otelRangeQuery = []qparam{
	q("from", "from", "RFC 3339 start"),
	q("to", "to", "RFC 3339 end"),
	q("range", "range", "Relative window (e.g. 15m, 1h, 6h, 24h, 7d, 30d, 90d; sets from and to)"),
}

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
		query: []qparam{q("state", "state", "firing (open, not acknowledged), acknowledged or resolved"), q("limit", "limit", "1-200 (default 50)"), q("before", "before", "The previous page's next")}},
	{name: "alert incident-ack", use: "Acknowledge an open alert incident: no longer counted as firing and no reminders, until new events reopen it or it resolves", method: "POST", path: orgP + "/alerts/incidents/{incident}/acknowledge", scope: "services:write",
		body: []field{str("evidence-at", "evidence_at", "The incident's evidence_at you have seen; newer events stay unacknowledged (default: everything so far)")}},
	{name: "alert silences", use: "List alert silences", method: "GET", path: orgP + "/alert-silences", scope: "org:read"},
	{name: "alert silence-create", use: "Create an alert silence window (suppresses outbound notifications while keeping incidents recorded)", method: "POST", path: orgP + "/alert-silences", scope: "services:write", dataFile: true,
		body: []field{str("rule", "rule_id", "Alert rule ID"), str("scope-project", "project_id", "Project ID"), str("scope-service", "service_id", "Service ID"),
			str("kind", "kind", "Alert kind"), str("reason", "reason", "Reason for silencing"), str("starts-at", "starts_at", "RFC 3339 start time (default now)"), req("ends-at", "ends_at", "RFC 3339 end time")}},
	{name: "alert silence-update", use: "Update an alert silence window or reason", method: "PATCH", path: orgP + "/alert-silences/{silence}", scope: "services:write", dataFile: true,
		body: []field{str("reason", "reason", "Reason for silencing"), str("starts-at", "starts_at", "RFC 3339 start time"), str("ends-at", "ends_at", "RFC 3339 end time")}},
	{name: "alert silence-delete", use: "Delete an alert silence", method: "DELETE", path: orgP + "/alert-silences/{silence}", scope: "services:write"},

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

	// ---- OpenTelemetry observability ----
	{name: "otel overview", use: "Service OTel ingestion status and 1h RED summary for a project", method: "GET", path: projP + "/otel/overview", scope: "projects:read",
		query: []qparam{otelEnvQuery}},
	{name: "otel service-map", use: "Cross-service caller/callee dependency edges for a project", method: "GET", path: projP + "/otel/service-map", scope: "projects:read",
		query: append([]qparam{otelEnvQuery}, otelRangeQuery...), before: otelRange},
	{name: "otel project-traces", use: "Search traces across all services in a project", method: "GET", path: projP + "/otel/traces", scope: "projects:read",
		query: append([]qparam{
			otelEnvQuery,
			q("service-id", "service_id", "Filter by service ID"),
			q("status", "status", "Filter by status (error, ok, unset)"),
			q("operation", "operation", "Filter by operation name"),
			q("http-status", "http_status", "Filter by HTTP status code"),
			q("deployment", "deployment_id", "Filter by deployment ID"),
			q("min-ms", "min_duration_ms", "Minimum duration in milliseconds"),
			q("trace-id", "trace_id", "Exact trace ID (hex) or X-Berth-Id / X-Berth-Request-Id"),
			q("request-id", "request_id", "Correlated X-Berth-Request-Id or X-Berth-Id"),
			q("limit", "limit", "Max traces to return"),
			q("before-id", "before_id", "Pagination cursor from previous page"),
		}, otelRangeQuery...), before: otelRange},
	{name: "otel env-preview", use: "Preview effective injected OTEL_* variables and ingestion status for a service", method: "GET", path: svcP + "/otel/env-preview", scope: "services:read",
		query: []qparam{otelEnvQuery}},
	{name: "otel red", use: "RED metrics (requests, error rate, P50/P95/P99) and top operations for a service", method: "GET", path: svcP + "/otel/red", scope: "services:read",
		query: append([]qparam{otelEnvQuery}, otelRangeQuery...), before: otelRange},
	{name: "otel traces", use: "Search stored traces for a service", method: "GET", path: svcP + "/otel/traces", scope: "services:read",
		query: append([]qparam{
			otelEnvQuery,
			q("status", "status", "Filter by status (error, ok, unset)"),
			q("operation", "operation", "Filter by operation name"),
			q("http-status", "http_status", "Filter by HTTP status code"),
			q("deployment", "deployment_id", "Filter by deployment ID"),
			q("min-ms", "min_duration_ms", "Minimum duration in milliseconds"),
			q("trace-id", "trace_id", "Exact trace ID (hex) or X-Berth-Id / X-Berth-Request-Id"),
			q("request-id", "request_id", "Correlated X-Berth-Request-Id or X-Berth-Id"),
			q("limit", "limit", "Max traces to return"),
			q("before-id", "before_id", "Pagination cursor from previous page"),
		}, otelRangeQuery...), before: otelRange},
	{name: "otel trace", use: "Full trace waterfall with all spans across services", method: "GET", path: orgP + "/traces/{trace}", scope: "services:read"},
	{name: "otel project-errors", use: "List grouped error issues across all services in a project", method: "GET", path: projP + "/errors", scope: "projects:read",
		query: []qparam{
			otelEnvQuery,
			q("service-id", "service_id", "Filter by service ID"),
			q("status", "status", "Filter by status (unresolved, open, regressed, resolved, ignored, all)"),
			q("q", "q", "Search error type, title, or culprit"),
			q("range", "range", "Time range (24h, 7d, 14d, 30d, all)"),
			q("sort", "sort", "Sort order (last_seen, first_seen, count)"),
			q("limit", "limit", "Max issues to return (1-200)"),
			q("cursor", "cursor", "Pagination cursor from previous page"),
		}},
	{name: "otel errors", use: "List grouped error issues for a service", method: "GET", path: svcP + "/errors", scope: "services:read",
		query: []qparam{
			otelEnvQuery,
			q("status", "status", "Filter by status (unresolved, open, regressed, resolved, ignored, all)"),
			q("q", "q", "Search error type, title, or culprit"),
			q("range", "range", "Time range (24h, 7d, 14d, 30d, all)"),
			q("sort", "sort", "Sort order (last_seen, first_seen, count)"),
			q("limit", "limit", "Max issues to return (1-200)"),
			q("cursor", "cursor", "Pagination cursor from previous page"),
		}},
	{name: "otel error", use: "Error issue detail with sample stacktrace, attributes, and 14d hourly trend", method: "GET", path: orgP + "/errors/{issue}", scope: "services:read"},
	{name: "otel error-update", use: "Update error issue status (open, resolved, ignored) or assignee", method: "PATCH", path: orgP + "/errors/{issue}", scope: "services:write",
		body: []field{
			str("status", "status", "New status (open, resolved, or ignored)"),
			str("assigned-to", "assigned_to", "Org member user ID (or empty string to unassign)"),
		}, before: needsBody("one of --status or --assigned-to is required")},
	{name: "otel error-delete", use: "Delete an error issue and its buckets", method: "DELETE", path: orgP + "/errors/{issue}", scope: "services:write"},
	{name: "otel sentry-dsn", use: "Show Sentry SDK-compatible DSN settings for a service environment", method: "GET", path: svcP + "/otel/sentry-dsn", scope: "services:read",
		query: []qparam{otelEnvQuery}},
	{name: "otel sentry-dsn-create", use: "Create or rotate the Sentry SDK-compatible DSN for a service environment", method: "POST", path: svcP + "/otel/sentry-dsn", scope: "services:write", emptyObject: true,
		body: []field{str("env", "environment_id", "Environment ID (default production)")}},
	{name: "otel sentry-dsn-delete", use: "Revoke the Sentry SDK-compatible DSN for a service environment", method: "DELETE", path: svcP + "/otel/sentry-dsn", scope: "services:write",
		query: []qparam{otelEnvQuery}},
	{name: "otel sourcemaps", use: "List uploaded Source Map v3 artifacts for a service", method: "GET", path: svcP + "/otel/sourcemaps", scope: "services:read",
		query: []qparam{q("release", "release", "Filter by release tag")}},
	{name: "otel sourcemap-upload", use: "Upload Source Map v3 (.map) file(s) for stacktrace symbolication", method: "POST", path: svcP + "/otel/sourcemaps", scope: "services:write", dataFile: true,
		body: []field{
			req("release", "release", "Release identifier (e.g. git SHA or version)"),
			str("deployment", "deployment_id", "Optional deployment ID"),
			str("file-path", "_.file-path", "Normalized asset URL/path (e.g. /assets/main.js)"),
			file("map-file", "_.map-file", "Source Map v3 JSON file (- for stdin)"),
			raw("files", "files", "Batch JSON list [{path, map}] (alternative to --file-path + --map-file)"),
		},
		before: sourceMapUploadBody},
	{name: "otel sourcemap-delete", use: "Delete an uploaded Source Map artifact", method: "DELETE", path: svcP + "/otel/sourcemaps/{sourcemap}", scope: "services:write"},

	// ---- OpenTelemetry export destinations ----
	{name: "otel-destinations list", use: "OpenTelemetry export destinations and org telemetry storage usage", method: "GET", path: orgP + "/otel-destinations", scope: "org:admin"},
	{name: "otel-destinations create", use: "Create an OTel export destination (owner; put credentials in headers, prefer --data-file)", method: "POST", path: orgP + "/otel-destinations", scope: "org:admin", dataFile: true,
		body: otelDestFields},
	{name: "otel-destinations update", use: "Replace an OTel export destination (owner): headers left out are removed (one without value keeps its saved value)", method: "PUT", path: orgP + "/otel-destinations/{destination}", scope: "org:admin", dataFile: true,
		body: otelDestUpdateFields},
	{name: "otel-destinations delete", use: "Delete an OTel export destination (owner)", method: "DELETE", path: orgP + "/otel-destinations/{destination}", scope: "org:admin"},
	{name: "otel-destinations test", use: "Send a test OTLP batch to a destination now (owner)", method: "POST", path: orgP + "/otel-destinations/{destination}/test", scope: "org:admin"},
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

var otelDestFields = []field{
	str("name", "name", "Destination name"),
	str("target-type", "target_type", "external (default) or service"),
	str("protocol", "protocol", "http (default) or grpc"),
	str("endpoint", "endpoint", "https:// OTLP endpoint (target_type external)"),
	str("target-service", "target_service_id", "Target Berth service ID (target_type service)"),
	num("target-port", "target_port", "Target Berth service port (target_type service)"),
	raw("headers", "headers", "JSON list [{name, value}] (credentials; prefer --data-file)"),
	list("signals", "signals", "Signals to export: traces,metrics,logs (comma-separated)"),
	list("projects", "project_ids", "Project IDs, comma-separated (empty: every project)"),
	boolean("include-previews", "include_previews", "Also export preview environments"),
	str("trace-url-template", "trace_url_template", "External https:// trace URL template with {{trace_id}}"),
	boolean("enabled", "enabled", "Export on or off (default on)"),
}

var otelDestUpdateFields = func() []field {
	out := append([]field(nil), otelDestFields...)
	for i := range out {
		switch out[i].flag {
		case "name", "headers":
			out[i].required = true
		}
	}
	return out
}()

func otelRange(in *invocation) error {
	r := in.query.Get("range")
	if r == "" {
		return nil
	}
	if in.query.Get("from") != "" || in.query.Get("to") != "" {
		return errors.New("--range cannot be combined with --from or --to")
	}
	dur, err := parseOtelRange(r)
	if err != nil {
		return err
	}
	in.query.Del("range")
	end := otelNow().UTC().Truncate(time.Second)
	in.query.Set("from", end.Add(-dur).Format(time.RFC3339))
	in.query.Set("to", end.Format(time.RFC3339))
	return nil
}

func parseOtelRange(raw string) (time.Duration, error) {
	s := strings.TrimSpace(strings.ToLower(raw))
	if strings.HasSuffix(s, "d") {
		n, err := strconv.Atoi(strings.TrimSuffix(s, "d"))
		if err != nil || n < 1 || n > 90 {
			return 0, fmt.Errorf("--range %q must be between 1m and 90d (e.g. 15m, 1h, 6h, 24h, 7d, 30d, 90d)", raw)
		}
		return time.Duration(n) * 24 * time.Hour, nil
	}
	dur, err := time.ParseDuration(s)
	if err != nil || dur < time.Minute || dur > 90*24*time.Hour {
		return 0, fmt.Errorf("--range %q must be between 1m and 90d (e.g. 15m, 1h, 6h, 24h, 7d, 30d, 90d)", raw)
	}
	return dur, nil
}

func sourceMapUploadBody(in *invocation) error {
	scratch, _ := in.body["_"].(map[string]any)
	delete(in.body, "_")
	fp, hasFP := scratch["file-path"].(string)
	mf, hasMF := scratch["map-file"]
	if hasFP != hasMF {
		return errors.New("--file-path and --map-file must be provided together")
	}
	if hasMF {
		if in.body["files"] != nil {
			return errors.New("--files cannot be combined with --file-path / --map-file")
		}
		raw, err := load(mf, "map-file")
		if err != nil {
			return err
		}
		s, ok := raw.(string)
		if !ok || strings.TrimSpace(s) == "" {
			return errors.New("--map-file is empty")
		}
		in.body["files"] = []any{map[string]any{"path": fp, "map": s}}
	}
	if in.body["files"] == nil {
		return errors.New("provide --file-path + --map-file, or --files / --data-file")
	}
	return nil
}
