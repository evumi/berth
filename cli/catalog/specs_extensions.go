package catalog

import (
	"errors"
	"fmt"
)

var extensionSpecs = []*spec{
	// ---- project WAF ----
	{name: "waf get", use: "WAF settings, platform limits and the effective production and preview policy", method: "GET", path: projP + "/waf", scope: "projects:read"},
	{name: "waf set", use: "Change WAF settings (merged onto the stored ones; a newly enabled environment starts in log mode)", method: "PUT", path: projP + "/waf", scope: "projects:write", dataFile: true,
		body: []field{boolean("production-enabled", "production.enabled", "Inspect production traffic"), str("production-mode", "production.mode", "Production mode: log or block"),
			num("production-paranoia", "production.paranoia", "Production paranoia level, 1-4"),
			boolean("previews-enabled", "previews.enabled", "Inspect preview traffic"), str("previews-mode", "previews.mode", "Preview mode: log or block"),
			num("previews-paranoia", "previews.paranoia", "Preview paranoia level, 1-4"),
			str("production-fail-mode", "production.fail_mode", "Production when inspection fails: inherit, open or closed"),
			str("previews-fail-mode", "previews.fail_mode", "Previews when inspection fails: inherit, open or closed"),
			raw("api-routes", "api_routes", "JSON list of API routes; replaces the stored list"),
			boolean("production-response-headers", "production.response_headers", "Also inspect production response headers"),
			boolean("previews-response-headers", "previews.response_headers", "Also inspect preview response headers"),
			boolean("production-attack-mode", "production.attack_mode.enabled", "Enable Edge WASM PoW Attack Mode for production"),
			num("production-attack-difficulty", "production.attack_mode.difficulty", "Production Attack Mode SHA-256 difficulty, 14-22 (default 18)"),
			num("production-attack-ttl", "production.attack_mode.ttl_minutes", "Production Attack Mode clearance TTL in minutes, 5-1440 (default 30)"),
			num("production-attack-auto-rps", "production.attack_mode.auto_trigger_rps", "Auto-engage production Attack Mode when host RPS exceeds threshold (0 = off, 10-100000)"),
			list("production-attack-bypass", "production.attack_mode.bypass_paths", "Production Attack Mode literal bypass path prefixes (comma-separated)"),
			boolean("previews-attack-mode", "previews.attack_mode.enabled", "Enable Edge WASM PoW Attack Mode for previews"),
			num("previews-attack-difficulty", "previews.attack_mode.difficulty", "Previews Attack Mode SHA-256 difficulty, 14-22 (default 18)"),
			num("previews-attack-ttl", "previews.attack_mode.ttl_minutes", "Previews Attack Mode clearance TTL in minutes, 5-1440 (default 30)"),
			num("previews-attack-auto-rps", "previews.attack_mode.auto_trigger_rps", "Auto-engage previews Attack Mode when host RPS exceeds threshold (0 = off, 10-100000)"),
			list("previews-attack-bypass", "previews.attack_mode.bypass_paths", "Previews Attack Mode literal bypass path prefixes (comma-separated)"),
			num("anomaly-threshold", "anomaly_threshold", "CRS anomaly score that blocks, 1-100"), num("body-limit-kb", "body_limit_kb", "Request body inspected, 0-1024 KiB"),
			str("production-detection", "production.detection.mode", "Production attack detection: off, observe (default) or enforce"),
			str("production-ban-scope", "production.detection.ban_scope", "What a production ban covers: environment, project or organization (owners only)"),
			str("previews-detection", "previews.detection.mode", "Preview attack detection: off, observe (default) or enforce"),
			str("previews-ban-scope", "previews.detection.ban_scope", "What a preview ban covers: environment, project or organization (owners only)"),
			str("production-ssrf", "production.ssrf", "Production rules for URLs that point into a network: off, log (default) or block (in block mode)"),
			str("previews-ssrf", "previews.ssrf", "The same for previews: off, log (default) or block (in block mode)"),
			boolean("allow-repo-config", "allow_repo_config", "Let the repository's berth config tighten the policy"),
			boolean("api-compat", "api_compat", "Allow PUT/PATCH/DELETE and common API body types (CRS 911100, 920420)")},
		before: needsBody("one of the setting flags or --data-file is required")},
	{name: "waf exclusion-add", use: "Exclude a CRS rule, optionally for a path prefix and target", method: "POST", path: projP + "/waf/exclusions", scope: "projects:write",
		body: []field{{flag: "rule-id", key: "rule_id", usage: "CRS rule ID", kind: KindInt, required: true}, str("path-prefix", "path_prefix", "Literal path"), str("path-match", "path_match", "How the path is compared: prefix (default), segment (it and what is under it) or exact"),
			str("target", "target", "Rule target, such as ARGS:content"), str("note", "note", "Why the exclusion exists")}},
	{name: "waf exclusion-remove", use: "Remove a WAF exclusion", method: "DELETE", path: projP + "/waf/exclusions/{exclusion}", scope: "projects:write"},
	{name: "waf presets", use: "Ready-made WAF rule presets with their parameters and whether this build can apply them", method: "GET", path: projP + "/waf/presets", scope: "projects:read"},
	{name: "waf preset-apply", use: "Add a preset's rules to the project (copies them as ordinary rules)", method: "POST", path: projP + "/waf/presets/{preset}/apply", scope: "projects:write",
		body: []field{raw("params", "params", "JSON object of parameter name to list of values, such as {\"paths\":[\"/wp-admin\"]}"), str("action", "action", "log or block (default: the preset's own)")}},
	{name: "waf rule-add", use: "Add a custom rule; --conditions is a JSON list of {field, op, values, not}", method: "POST", path: projP + "/waf/rules", scope: "projects:write", dataFile: true,
		body: []field{req("name", "name", "Rule name"), req("action", "action", "log or block"), {flag: "conditions", key: "conditions", usage: "JSON list of {field, op, values, not}: field path, method, user_agent, client_ip or country", kind: KindJSON, required: true},
			boolean("enabled", "enabled", "Whether the rule runs (default true)"), str("scope", "scope", "all (default), production or previews"),
			raw("rate", "rate", "JSON {requests, window_seconds} to count matches per client and node; the rule hits over the limit")}},
	{name: "waf rule-update", use: "Change a custom rule (`--rate null` removes its rate limit)", method: "PATCH", path: projP + "/waf/rules/{rule}", scope: "projects:write", dataFile: true,
		body: []field{str("name", "name", "Rule name"), boolean("enabled", "enabled", "Whether the rule runs"), str("action", "action", "log or block"), str("scope", "scope", "all, production or previews"),
			raw("conditions", "conditions", "JSON list of {field, op, values, not}, replacing the current conditions"), raw("rate", "rate", "JSON {requests, window_seconds}, or null to remove")},
		before: needsBody("one of the rule flags or --data-file is required")},
	{name: "waf rule-remove", use: "Delete a custom rule (its code is never assigned again)", method: "DELETE", path: projP + "/waf/rules/{rule}", scope: "projects:write"},
	{name: "waf events", use: "Matching WAF events, newest first", method: "GET", path: projP + "/waf/events", scope: "projects:read",
		query: []qparam{q("env-id", "env", "Only this environment"), q("service-id", "service", "Only this service"), q("action", "action", "log or block"), q("rule-id", "rule_id", "CRS rule ID"),
			q("request-id", "request_id", "Request ID"), q("before", "before", "The previous page's next"), q("limit", "limit", "1-200 (default 50)")}},
	{name: "waf detections", use: "Clients attack detection noticed, limited or banned, newest first, and the state of each ingress node", method: "GET", path: projP + "/waf/detections", scope: "projects:read",
		query: []qparam{q("env-id", "env", "Only this environment"), q("level", "level", "observe, limit or ban"), q("active", "active", "1: only bans in force"),
			q("before", "before", "The previous page's next_before"), q("limit", "limit", "1-200 (default 50)")}},
	{name: "waf release", use: "Lift a temporary ban that is in force", method: "POST", path: projP + "/waf/detections/{detection}/release", scope: "projects:write"},
	{name: "waf ip-blocks", use: "Blocked IP addresses of a project and of the whole organization, newest first", method: "GET", path: projP + "/waf/ip-blocks", scope: "projects:read",
		query: []qparam{q("active", "active", "1: only those in force"), q("before", "before", "The previous page's next_before"), q("limit", "limit", "1-200 (default 50)")}},
	{name: "waf ip-block", use: "Block an IP address at every ingress node with 403, whatever the WAF mode is", method: "POST", path: projP + "/waf/ip-blocks", scope: "projects:write",
		body: []field{req("address", "address", "IP address, or a range in CIDR notation"), req("scope", "scope", "environment, project or organization"), str("env-id", "environment_id", "Environment ID, for scope environment"), num("minutes", "duration_minutes", "How long, in minutes (default 60)"), boolean("permanent", "permanent", "No end (owners only)"),
			str("reason", "reason", "Why, for your colleagues"), boolean("confirm", "confirm", "Go ahead after reading the warnings of an earlier answer")}},
	{name: "waf ip-unblock", use: "Lift an IP block", method: "DELETE", path: projP + "/waf/ip-blocks/{block}", scope: "projects:write"},
	{name: "waf event-keys", use: "Keys applications sign their security events with (never the values)", method: "GET", path: projP + "/waf/event-keys", scope: "projects:read"},
	{name: "waf event-key-create", use: "Make a security event key for an environment; the value is shown this once and given to containers deployed after it", method: "POST", path: projP + "/waf/event-keys", scope: "projects:write",
		body: []field{req("env-id", "environment_id", "Environment ID")}},
	{name: "waf event-key-remove", use: "Delete a security event key; events signed with it are refused", method: "DELETE", path: projP + "/waf/event-keys/{key}", scope: "projects:write"},
	{name: "waf gateway-keys", use: "Keys a service's own gateway signs visitor addresses with (never the values)", method: "GET", path: projP + "/waf/gateway-keys", scope: "projects:read"},
	{name: "waf gateway-key-create", use: "Make a gateway key for a service in an environment; the value is shown this once", method: "POST", path: projP + "/waf/gateway-keys", scope: "projects:write",
		body: []field{req("env-id", "environment_id", "Environment ID"), req("service-id", "service_id", "Service ID")}},
	{name: "waf gateway-key-remove", use: "Delete a gateway key; visitor addresses signed with it are no longer believed", method: "DELETE", path: projP + "/waf/gateway-keys/{key}", scope: "projects:write"},
	{name: "waf health", use: "What inspections took in the last hour and why some had no verdict, by service and node", method: "GET", path: projP + "/waf/health", scope: "projects:read"},
	{name: "waf routes-observed", use: "Requests refused or logged for their method or content type alone, by route: candidates for an API route", method: "GET", path: projP + "/waf/api-routes/observed", scope: "projects:read"},
	{name: "waf routes-preview", use: "What the API routes would do with a request; changes nothing", method: "POST", path: projP + "/waf/api-routes/preview", scope: "projects:read",
		body: []field{req("method", "method", "Request method"), req("path", "path", "Request path"), str("content-type", "content_type", "Content-Type of the request"), str("service-id", "service_id", "Service ID"),
			str("kind", "kind", "production (default) or previews"), raw("api-routes", "api_routes", "JSON list of routes to try instead of the stored ones")}},
	{name: "waf stats", use: "Retained matching-event totals", method: "GET", path: projP + "/waf/stats", scope: "projects:read"},

	// ---- JavaScript extensions ----
	{name: "script list", use: "Script versions and active bindings of a project", method: "GET", path: projP + "/scripts", scope: "projects:read"},
	{name: "script create", use: "Save an immutable script version (owner)", method: "POST", path: projP + "/scripts", scope: "org:admin",
		body:   []field{req("name", "name", "Version name"), req("kind", "kind", "request, webhook, deploy, otel_sampling, otel_alert or otel_error_group"), str("source", "source", "JavaScript source (or --source-file)"), sourceFile},
		before: scriptSource("")},
	{name: "script bind", use: "Activate a script version for a kind (owner; --version \"\" disables)", method: "PUT", path: projP + "/scripts/bindings/{kind}", scope: "org:admin",
		body: scriptBindFields},
	{name: "script test", use: "Run a script on a synthetic input, with no effects (owner)", method: "POST", path: projP + "/scripts/test", scope: "org:admin",
		body:   []field{req("kind", "kind", "request, webhook, deploy, otel_sampling, otel_alert or otel_error_group"), str("source", "source", "JavaScript source (or --source-file)"), sourceFile, raw("input", "input", "JSON test input")},
		before: scriptSource("")},
	{name: "script webhooks", use: "Signed webhook endpoints of a project (never their keys)", method: "GET", path: projP + "/scripts/webhooks", scope: "projects:read"},
	{name: "script webhook-create", use: "Create a signed webhook endpoint that runs the webhook script for a service (owner)", method: "POST", path: projP + "/scripts/webhooks", scope: "org:admin",
		body: []field{req("service", "service_id", "Service the webhook deploys"), req("env", "environment_id", "Environment ID"),
			str("secret", "secret", "Signing secret, 32-256 bytes (prefer --secret-file)"), file("secret-file", "_.secret-file", "Read the signing secret from a file (- for stdin)")},
		before: fromFiles(fileFlag{"secret-file", "secret", "secret"})},
	{name: "script webhook-delete", use: "Revoke a webhook endpoint (owner)", method: "DELETE", path: projP + "/scripts/webhooks/{webhook}", scope: "org:admin"},
	{name: "script notification-list", use: "Notification template versions and binding (owner)", method: "GET", path: orgP + "/notifications/scripts", scope: "org:admin"},
	{name: "script notification-create", use: "Save an immutable notification template version (owner)", method: "POST", path: orgP + "/notifications/scripts", scope: "org:admin",
		body:   []field{req("name", "name", "Version name"), str("source", "source", "JavaScript source (or --source-file)"), sourceFile},
		before: scriptSource("notification")},
	{name: "script notification-bind", use: "Activate a notification template version (owner; --version \"\" disables)", method: "PUT", path: orgP + "/notifications/scripts/binding", scope: "org:admin",
		body: scriptBindFields},
	{name: "script notification-test", use: "Run a notification template on a synthetic input (owner)", method: "POST", path: orgP + "/notifications/scripts/test", scope: "org:admin",
		body:   []field{str("source", "source", "JavaScript source (or --source-file)"), sourceFile, raw("input", "input", "JSON test input")},
		before: scriptSource("notification")},
}

var sourceFile = file("source-file", "_.source-file", "Read the JavaScript source from a file (- for stdin)")

var scriptBindFields = []field{req("version", "version_id", "Script version ID (\"\" disables)"), boolean("fail-closed", "fail_closed", "Refuse the request when the script fails"),
	num("revision", "revision", "The binding's current revision (a stale one is 409)")}

// scriptSource reads --source-file, requires a source and fixes the kind of org templates.
func scriptSource(kind string) func(*invocation) error {
	files := fromFiles(fileFlag{"source-file", "source", "source"})
	return func(in *invocation) error {
		if err := files(in); err != nil {
			return err
		}
		if in.body["source"] == nil {
			return errors.New("--source or --source-file is required")
		}
		if kind != "" {
			in.body["kind"] = kind
		}
		return nil
	}
}

// fileFlag is a file flag ("_."-keyed) whose content becomes a body key that a value flag
// also fills.
type fileFlag struct{ file, valueFlag, key string }

// fromFiles reads the given file flags into their body keys; a file and its value flag are
// exclusive.
func fromFiles(flags ...fileFlag) func(*invocation) error {
	return func(in *invocation) error {
		scratch, _ := in.body["_"].(map[string]any)
		delete(in.body, "_")
		for _, f := range flags {
			v, ok := scratch[f.file]
			if !ok {
				continue
			}
			if in.body[f.key] != nil {
				return fmt.Errorf("--%s and --%s are exclusive", f.valueFlag, f.file)
			}
			s, err := load(v, f.file)
			if err != nil {
				return err
			}
			in.body[f.key] = s
		}
		return nil
	}
}

// templateSource reads --template-file and requires a template document.
var templateSource = func() func(*invocation) error {
	files := fromFiles(fileFlag{"template-file", "template", "template"})
	return func(in *invocation) error {
		if err := files(in); err != nil {
			return err
		}
		if in.body["template"] == nil {
			return errors.New("--template or --template-file is required")
		}
		return nil
	}
}()
