package cli

const queue = penv + "/queues/orders"

var queueCases = []specCase{
	{spec: "queue list", args: []string{"queue", "list", "--org", "org_1", "--project", "prj_1", "--env", "env_1"}, method: "GET", uri: penv + "/queues"},
	{spec: "queue get", args: []string{"queue", "get", "--org", "org_1", "--project", "prj_1", "--env", "env_1", "--queue", "orders"}, method: "GET", uri: queue},
	{spec: "queue create", args: []string{"queue", "create", "--org", "org_1", "--project", "prj_1", "--env", "env_1", "--name", "orders", "--mode", "push", "--consumer", "svc_1", "--path", "/queue", "--max-batch-size", "20", "--concurrency", "4"}, method: "POST", uri: penv + "/queues",
		body: `{"name":"orders","mode":"push","consumer_service_id":"svc_1","path":"/queue","max_batch_size":20,"concurrency":4}`},
	{spec: "queue create", args: []string{"queue", "create", "--org", "org_1", "--project", "prj_1", "--env", "env_1", "--name", "jobs", "--mode", "pull", "--bindings", "svc_1,svc_2"}, method: "POST", uri: penv + "/queues", body: `{"name":"jobs","mode":"pull","binding_service_ids":["svc_1","svc_2"]}`},
	{spec: "queue update", args: []string{"queue", "update", "--org", "org_1", "--project", "prj_1", "--env", "env_1", "--queue", "orders", "--max-attempts", "3", "--retention-seconds", "86400"}, method: "PATCH", uri: queue, body: `{"max_attempts":3,"retention_seconds":86400}`},
	{spec: "queue update", args: []string{"queue", "update", "--org", "org_1", "--project", "prj_1", "--env", "env_1", "--queue", "orders", "--bindings", ""}, method: "PATCH", uri: queue, body: `{"binding_service_ids":[]}`},
	{spec: "queue delete", args: []string{"queue", "delete", "--org", "org_1", "--project", "prj_1", "--env", "env_1", "--queue", "orders"}, method: "DELETE", uri: queue},
	{spec: "queue send", args: []string{"queue", "send", "--org", "org_1", "--project", "prj_1", "--env", "env_1", "--queue", "orders", "--body", `{"id":7}`, "--delay-seconds", "30"}, method: "POST", uri: queue + "/messages", body: `{"body":{"id":7},"delay_seconds":30}`},
	{spec: "queue send", args: []string{"queue", "send", "--org", "org_1", "--project", "prj_1", "--env", "env_1", "--queue", "orders", "--body", "hello", "--content-type", "text", "--dedup-id", "d1"}, method: "POST", uri: queue + "/messages", body: `{"body":"hello","content_type":"text","dedup_id":"d1"}`},
	{spec: "queue message", args: []string{"queue", "message", "--org", "org_1", "--project", "prj_1", "--env", "env_1", "--queue", "orders", "--id", "msg_1"}, method: "GET", uri: queue + "/messages/msg_1"},
	{spec: "queue deliveries", args: []string{"queue", "deliveries", "--org", "org_1", "--project", "prj_1", "--env", "env_1", "--queue", "orders", "--limit", "20"}, method: "GET", uri: queue + "/deliveries?limit=20"},
	{spec: "queue dlq", args: []string{"queue", "dlq", "--org", "org_1", "--project", "prj_1", "--env", "env_1", "--queue", "orders"}, method: "GET", uri: queue + "/dlq"},
	{spec: "queue dlq-replay", args: []string{"queue", "dlq-replay", "--org", "org_1", "--project", "prj_1", "--env", "env_1", "--queue", "orders", "--all"}, method: "POST", uri: queue + "/dlq/replay", body: `{"all":true}`},
	{spec: "queue get", args: []string{"queue", "get", "--org", "org_1", "--project", "prj_1", "--env", "env_1", "--queue", "orders", "--region", "sg"}, method: "GET", uri: queue + "?region=sg"},
	{spec: "queue list", args: []string{"queue", "list", "--org", "org_1", "--project", "prj_1", "--env", "env_1", "--region", "sg"}, method: "GET", uri: penv + "/queues?region=sg"},
	{spec: "queue send", args: []string{"queue", "send", "--org", "org_1", "--project", "prj_1", "--env", "env_1", "--queue", "orders", "--body", "{}", "--region", "sg"}, method: "POST", uri: queue + "/messages?region=sg", body: `{"body":{}}`},
	{spec: "queue message", args: []string{"queue", "message", "--org", "org_1", "--project", "prj_1", "--env", "env_1", "--queue", "orders", "--id", "m1", "--region", "sg"}, method: "GET", uri: queue + "/messages/m1?region=sg"},
	{spec: "queue deliveries", args: []string{"queue", "deliveries", "--org", "org_1", "--project", "prj_1", "--env", "env_1", "--queue", "orders", "--region", "sg"}, method: "GET", uri: queue + "/deliveries?region=sg"},
	{spec: "queue dlq", args: []string{"queue", "dlq", "--org", "org_1", "--project", "prj_1", "--env", "env_1", "--queue", "orders", "--region", "sg"}, method: "GET", uri: queue + "/dlq?region=sg"},
	{spec: "queue dlq-replay", args: []string{"queue", "dlq-replay", "--org", "org_1", "--project", "prj_1", "--env", "env_1", "--queue", "orders", "--all", "--region", "sg"}, method: "POST", uri: queue + "/dlq/replay?region=sg", body: `{"all":true}`},
	{spec: "queue dlq-purge", args: []string{"queue", "dlq-purge", "--org", "org_1", "--project", "prj_1", "--env", "env_1", "--queue", "orders", "--all", "--region", "sg"}, method: "POST", uri: queue + "/dlq/purge?region=sg", body: `{"all":true}`},
	{spec: "queue create", args: []string{"queue", "create", "--org", "org_1", "--project", "prj_1", "--env", "env_1", "--name", "jobs", "--mode", "pull", "--route-to-consumers"}, method: "POST", uri: penv + "/queues", body: `{"name":"jobs","mode":"pull","route_to_consumers":true}`},
	{spec: "queue update", args: []string{"queue", "update", "--org", "org_1", "--project", "prj_1", "--env", "env_1", "--queue", "orders", "--route-to-consumers=false"}, method: "PATCH", uri: queue, body: `{"route_to_consumers":false}`},
	{spec: "queue dlq-purge", args: []string{"queue", "dlq-purge", "--org", "org_1", "--project", "prj_1", "--env", "env_1", "--queue", "orders", "--ids", "m1,m2"}, method: "POST", uri: queue + "/dlq/purge", body: `{"ids":["m1","m2"]}`},

	{spec: "alarm list", args: []string{"alarm", "list", "--org", "org_1", "--project", "prj_1", "--env", "env_1", "--limit", "5"}, method: "GET", uri: penv + "/alarms?limit=5"},
	{spec: "alarm target", args: []string{"alarm", "target", "--org", "org_1", "--project", "prj_1", "--env", "env_1", "--consumer", "svc_1", "--path", "/alarm", "--timeout-seconds", "20"}, method: "PUT", uri: penv + "/alarms/target", body: `{"consumer_service_id":"svc_1","path":"/alarm","timeout_seconds":20}`},
	{spec: "alarm target-clear", args: []string{"alarm", "target-clear", "--org", "org_1", "--project", "prj_1", "--env", "env_1"}, method: "DELETE", uri: penv + "/alarms/target"},
	{spec: "alarm cancel", args: []string{"alarm", "cancel", "--org", "org_1", "--project", "prj_1", "--env", "env_1", "--key", "user 1"}, method: "DELETE", uri: penv + "/alarms/user%201"},
	{spec: "alarm deliveries", args: []string{"alarm", "deliveries", "--org", "org_1", "--project", "prj_1", "--env", "env_1"}, method: "GET", uri: penv + "/alarms/deliveries"},
	{spec: "alarm dead", args: []string{"alarm", "dead", "--org", "org_1", "--project", "prj_1", "--env", "env_1", "--cursor", "c1"}, method: "GET", uri: penv + "/alarms/dead?cursor=c1"},
	{spec: "alarm message", args: []string{"alarm", "message", "--org", "org_1", "--project", "prj_1", "--env", "env_1", "--id", "alm_1"}, method: "GET", uri: penv + "/alarms/messages/alm_1"},
	{spec: "alarm dead-replay", args: []string{"alarm", "dead-replay", "--org", "org_1", "--project", "prj_1", "--env", "env_1", "--ids", "a1"}, method: "POST", uri: penv + "/alarms/dead/replay", body: `{"ids":["a1"]}`},
	{spec: "alarm dead-purge", args: []string{"alarm", "dead-purge", "--org", "org_1", "--project", "prj_1", "--env", "env_1", "--all"}, method: "POST", uri: penv + "/alarms/dead/purge", body: `{"all":true}`},

	{spec: "api-token list", args: []string{"api-token", "list", "--org", "org_1", "--project", "prj_1"}, method: "GET", uri: prj + "/api-tokens"},
	{spec: "api-token create", args: []string{"api-token", "create", "--org", "org_1", "--project", "prj_1", "--name", "ci", "--env", "env_1", "--permissions", "queues:send,queues:consume", "--expires-in-days", "30"}, method: "POST", uri: prj + "/api-tokens", body: `{"name":"ci","environment_id":"env_1","permissions":["queues:send","queues:consume"],"expires_in_days":30}`},
	{spec: "api-token revoke", args: []string{"api-token", "revoke", "--org", "org_1", "--project", "prj_1", "--token", "tok_1"}, method: "DELETE", uri: prj + "/api-tokens/tok_1"},

	// validation
	{args: []string{"queue", "dlq-replay", "--org", "org_1", "--project", "prj_1", "--env", "env_1", "--queue", "orders"}, errContains: "--all or --ids"},
	{args: []string{"queue", "send", "--org", "org_1", "--project", "prj_1", "--env", "env_1", "--queue", "orders", "--body", "not json"}, errContains: "must be JSON"},
	{args: []string{"queue", "create", "--org", "org_1", "--project", "prj_1", "--env", "env_1", "--name", "orders"}, errContains: "--mode is required"},
	{args: []string{"api-token", "create", "--org", "org_1", "--project", "prj_1", "--name", "ci", "--env", "env_1"}, errContains: "--permissions is required"},
}
