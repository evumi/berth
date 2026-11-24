package catalog

import "errors"

// regionQuery picks one Valkey cell of a regional project; the routes ignore it otherwise.
var regionQuery = q("region", "region", "Valkey cell region of a regional project (default: the home cell)")

var queueSpecs = []*spec{
	// ---- queues ----
	{name: "queue list", use: "Queues of an environment", method: "GET", path: penvP + "/queues", scope: "capabilities:read", query: []qparam{regionQuery}},
	{name: "queue get", use: "A queue with its last hour series", method: "GET", path: queueP, scope: "capabilities:read", query: []qparam{regionQuery}},
	{name: "queue create", use: "Create a queue", method: "POST", path: penvP + "/queues", scope: "capabilities:write", dataFile: true,
		body: []field{req("name", "name", "Queue name"), req("mode", "mode", "push or pull"), str("consumer", "consumer_service_id", "Consumer service (push)"), str("path", "path", "Consumer path (push)"),
			num("max-batch-size", "max_batch_size", "1-100"), num("max-batch-timeout", "max_batch_timeout", "0-60 s"), num("concurrency", "concurrency", "1-100"), num("max-attempts", "max_attempts", "1-20"),
			num("timeout-seconds", "timeout_seconds", "1-900"), num("retention-seconds", "retention_seconds", "3600-604800"),
			list("bindings", "binding_service_ids", "Services bound to the queue, comma-separated (whole list; \"\" clears)"),
			boolean("route-to-consumers", "route_to_consumers", "Regional projects: a send without --region goes to the nearest cell with a consumer (moves messages across regions; default false)")}},
	{name: "queue update", use: "Change queue settings", method: "PATCH", path: queueP, scope: "capabilities:write", dataFile: true,
		body: []field{str("mode", "mode", "push or pull"), str("consumer", "consumer_service_id", "Consumer service"), str("path", "path", "Consumer path"),
			num("max-batch-size", "max_batch_size", "1-100"), num("max-batch-timeout", "max_batch_timeout", "0-60 s"), num("concurrency", "concurrency", "1-100"), num("max-attempts", "max_attempts", "1-20"),
			num("timeout-seconds", "timeout_seconds", "1-900"), num("retention-seconds", "retention_seconds", "3600-604800"),
			list("bindings", "binding_service_ids", "Services bound to the queue, comma-separated (whole list; \"\" clears)"),
			boolean("route-to-consumers", "route_to_consumers", "Regional projects: a send without --region goes to the nearest cell with a consumer (moves messages across regions; default false)")}},
	{name: "queue delete", use: "Delete a queue and its messages", method: "DELETE", path: queueP, scope: "capabilities:write"},
	{name: "queue send", use: "Send a message", method: "POST", path: queueP + "/messages", scope: "databases:query", query: []qparam{regionQuery},
		body: []field{req("body", "body", "Message body"), str("content-type", "content_type", "json (default), text or bytes"), num("delay-seconds", "delay_seconds", "Delay"), str("dedup-id", "dedup_id", "Deduplication ID")},
		before: func(in *invocation) error {
			if ct, _ := in.body["content_type"].(string); ct == "" || ct == "json" {
				if s, ok := in.body["body"].(string); ok {
					if !isJSON(s) {
						return errors.New("--body must be JSON for content type json; use --content-type text")
					}
					in.body["body"] = rawJSON(s)
				}
			}
			return nil
		}},
	{name: "queue message", use: "One message by ID", method: "GET", path: queueP + "/messages/{id}", scope: "databases:read", query: []qparam{regionQuery}},
	{name: "queue deliveries", use: "Newest delivery records", method: "GET", path: queueP + "/deliveries", scope: "capabilities:read", query: []qparam{q("limit", "limit", "1-200"), regionQuery}},
	{name: "queue dlq", use: "Dead letters, newest first", method: "GET", path: queueP + "/dlq", scope: "databases:read", query: []qparam{q("limit", "limit", "1-200"), q("cursor", "cursor", "Page cursor"), regionQuery}},
	{name: "queue dlq-replay", use: "Put dead letters back on the queue", method: "POST", path: queueP + "/dlq/replay", scope: "databases:query", query: []qparam{regionQuery}, body: []field{boolean("all", "all", "Every dead letter"), list("ids", "ids", "Message IDs")}, before: allOrIDs},
	{name: "queue dlq-purge", use: "Delete dead letters", method: "POST", path: queueP + "/dlq/purge", scope: "databases:query", query: []qparam{regionQuery}, body: []field{boolean("all", "all", "Every dead letter"), list("ids", "ids", "Message IDs")}, before: allOrIDs},

	// ---- alarms ----
	{name: "alarm list", use: "Pending alarms, target and stats", method: "GET", path: alarmP, scope: "capabilities:read", query: []qparam{q("limit", "limit", "1-200"), q("cursor", "cursor", "Page cursor")}},
	{name: "alarm target", use: "Set the consumer of due alarms", method: "PUT", path: alarmP + "/target", scope: "capabilities:write",
		body: []field{req("consumer", "consumer_service_id", "Consumer service"), req("path", "path", "Consumer path"), num("timeout-seconds", "timeout_seconds", "1-900")}},
	{name: "alarm target-clear", use: "Remove the target (due alarms wait)", method: "DELETE", path: alarmP + "/target", scope: "capabilities:write"},
	{name: "alarm cancel", use: "Cancel an alarm by key", method: "DELETE", path: alarmP + "/{key}", scope: "databases:query", escaped: []string{"key"}},
	{name: "alarm deliveries", use: "Newest deliveries", method: "GET", path: alarmP + "/deliveries", scope: "capabilities:read", query: []qparam{q("limit", "limit", "1-200")}},
	{name: "alarm dead", use: "Failed alarms", method: "GET", path: alarmP + "/dead", scope: "databases:read", query: []qparam{q("limit", "limit", "1-200"), q("cursor", "cursor", "Page cursor")}},
	{name: "alarm message", use: "One alarm with its data", method: "GET", path: alarmP + "/messages/{id}", scope: "databases:read"},
	{name: "alarm dead-replay", use: "Fire failed alarms again", method: "POST", path: alarmP + "/dead/replay", scope: "databases:query", body: []field{boolean("all", "all", "Every failed alarm"), list("ids", "ids", "Alarm IDs")}, before: allOrIDs},
	{name: "alarm dead-purge", use: "Delete failed alarms", method: "POST", path: alarmP + "/dead/purge", scope: "databases:query", body: []field{boolean("all", "all", "Every failed alarm"), list("ids", "ids", "Alarm IDs")}, before: allOrIDs},

	// ---- api tokens ----
	{name: "api-token list", use: "Project API tokens", method: "GET", path: projP + "/api-tokens", scope: "projects:read"},
	{name: "api-token create", use: "Create a token (the secret is shown once)", method: "POST", path: projP + "/api-tokens", scope: "api_tokens:write",
		body: []field{req("name", "name", "Name"), req("env", "environment_id", "Environment ID (or BERTH_ENV)"), req("permissions", "permissions", "queues:send,queues:consume"), num("expires-in-days", "expires_in_days", "1-3650")},
		before: func(in *invocation) error {
			if s, ok := in.body["permissions"].(string); ok {
				in.body["permissions"] = splitList(s)
			}
			return nil
		}},
	{name: "api-token revoke", use: "Revoke a token", method: "DELETE", path: projP + "/api-tokens/{token}", scope: "api_tokens:write"},
}
