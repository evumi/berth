package cli

var monitorCases = []specCase{
	{spec: "alert kinds", args: []string{"alert", "kinds", "--org", "org_1"}, method: "GET", uri: org + "/alerts/kinds"},
	{spec: "alert rules", args: []string{"alert", "rules", "--org", "org_1"}, method: "GET", uri: org + "/alerts/rules"},
	{spec: "alert rule-create", args: []string{"alert", "rule-create", "--org", "org_1", "--kind", "http_5xx_rate", "--scope-service", "svc_1", "--threshold", "2.5", "--window-seconds", "300"}, method: "POST", uri: org + "/alerts/rules", body: `{"kind":"http_5xx_rate","service_id":"svc_1","threshold":2.5,"window_seconds":300}`},
	{spec: "alert rule-update", args: []string{"alert", "rule-update", "--org", "org_1", "--rule", "alr_1", "--enabled=false"}, method: "PATCH", uri: org + "/alerts/rules/alr_1", body: `{"enabled":false}`},
	{spec: "alert rule-delete", args: []string{"alert", "rule-delete", "--org", "org_1", "--rule", "alr_1"}, method: "DELETE", uri: org + "/alerts/rules/alr_1"},
	{spec: "alert incidents", args: []string{"alert", "incidents", "--org", "org_1", "--state", "firing", "--limit", "10"}, method: "GET", uri: org + "/alerts/incidents?limit=10&state=firing"},

	{spec: "uptime list", args: []string{"uptime", "list", "--org", "org_1"}, method: "GET", uri: org + "/uptime/monitors"},
	{spec: "uptime get", args: []string{"uptime", "get", "--org", "org_1", "--monitor", "upm_1"}, method: "GET", uri: org + "/uptime/monitors/upm_1"},
	{spec: "uptime create", args: []string{"uptime", "create", "--org", "org_1", "--url", "https://example.com/health", "--interval-seconds", "30", "--keyword", "ok", "--link-service", "svc_1"}, method: "POST", uri: org + "/uptime/monitors", body: `{"url":"https://example.com/health","interval_seconds":30,"keyword":"ok","service_id":"svc_1"}`},
	{spec: "uptime update", args: []string{"uptime", "update", "--org", "org_1", "--monitor", "upm_1", "--enabled=false"}, method: "PATCH", uri: org + "/uptime/monitors/upm_1", body: `{"enabled":false}`},
	{spec: "uptime delete", args: []string{"uptime", "delete", "--org", "org_1", "--monitor", "upm_1"}, method: "DELETE", uri: org + "/uptime/monitors/upm_1"},
	{spec: "uptime service", args: []string{"uptime", "service", "--org", "org_1", "--service", "svc_1", "--env", "env_1"}, method: "GET", uri: svc + "/uptime?environment=env_1"},
	{spec: "uptime service-add", args: []string{"uptime", "service-add", "--org", "org_1", "--service", "svc_1", "--domain", "dom_1"}, method: "POST", uri: svc + "/uptime", body: `{"domain_id":"dom_1"}`},

	{spec: "log-drain list", args: []string{"log-drain", "list", "--org", "org_1"}, method: "GET", uri: org + "/log-drains"},
	{spec: "log-drain get", args: []string{"log-drain", "get", "--org", "org_1", "--drain", "ldr_1"}, method: "GET", uri: org + "/log-drains/ldr_1"},
	{spec: "log-drain create", args: []string{"log-drain", "create", "--org", "org_1", "--name", "otel", "--endpoint", "https://otel.example.com", "--projects", "prj_1", "--include-build-logs"}, method: "POST", uri: org + "/log-drains", body: `{"name":"otel","endpoint":"https://otel.example.com","project_ids":["prj_1"],"include_build_logs":true}`},
	{spec: "log-drain create", args: []string{"log-drain", "create", "--org", "org_1", "--data-file", "@FILE@"}, file: `{"name":"otel","endpoint":"https://otel.example.com","headers":[{"name":"Authorization","value":"Bearer x"}]}`, method: "POST", uri: org + "/log-drains", body: `{"name":"otel","endpoint":"https://otel.example.com","headers":[{"name":"Authorization","value":"Bearer x"}]}`},
	{spec: "log-drain update", args: []string{"log-drain", "update", "--org", "org_1", "--drain", "ldr_1", "--name", "otel", "--protocol", "grpc", "--endpoint", "https://otel.example.com:4317", "--headers", `[{"name":"Authorization"}]`}, method: "PUT", uri: org + "/log-drains/ldr_1", body: `{"name":"otel","protocol":"grpc","endpoint":"https://otel.example.com:4317","headers":[{"name":"Authorization"}]}`},
	{spec: "log-drain update", args: []string{"log-drain", "update", "--org", "org_1", "--drain", "ldr_1", "--data-file", "@FILE@"}, file: `{"name":"otel","endpoint":"https://otel.example.com","headers":[]}`, method: "PUT", uri: org + "/log-drains/ldr_1", body: `{"name":"otel","endpoint":"https://otel.example.com","headers":[]}`},
	{spec: "log-drain delete", args: []string{"log-drain", "delete", "--org", "org_1", "--drain", "ldr_1"}, method: "DELETE", uri: org + "/log-drains/ldr_1"},
	{spec: "log-drain test", args: []string{"log-drain", "test", "--org", "org_1", "--drain", "ldr_1"}, method: "POST", uri: org + "/log-drains/ldr_1/test"},

	// validation
	{args: []string{"alert", "rule-create", "--org", "org_1"}, errContains: "--kind is required"},
	{args: []string{"alert", "rule-update", "--org", "org_1", "--rule", "alr_1"}, errContains: "one of --enabled"},
	{args: []string{"uptime", "create", "--org", "org_1"}, errContains: "--url is required"},
	{args: []string{"log-drain", "update", "--org", "org_1", "--drain", "ldr_1", "--name", "otel", "--endpoint", "https://otel.example.com"}, errContains: "--headers is required"},
	{args: []string{"uptime", "update", "--org", "org_1", "--monitor", "upm_1"}, errContains: "a monitor field"},
}
