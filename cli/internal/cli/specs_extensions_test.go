package cli

var extensionCases = []specCase{
	{spec: "waf get", args: []string{"waf", "get", "--org", "org_1", "--project", "prj_1"}, method: "GET", uri: prj + "/waf"},
	{spec: "waf set", args: []string{"waf", "set", "--org", "org_1", "--project", "prj_1", "--production-enabled", "--production-mode", "block", "--previews-paranoia", "2"}, method: "PUT", uri: prj + "/waf", body: `{"production":{"enabled":true,"mode":"block"},"previews":{"paranoia":2}}`},
	{spec: "waf set", args: []string{"waf", "set", "--org", "org_1", "--project", "prj_1", "--production-fail-mode", "closed", "--previews-response-headers", "--anomaly-threshold", "7", "--body-limit-kb", "256"}, method: "PUT", uri: prj + "/waf", body: `{"production":{"fail_mode":"closed"},"previews":{"response_headers":true},"anomaly_threshold":7,"body_limit_kb":256}`},
	{spec: "waf set", args: []string{"waf", "set", "--org", "org_1", "--project", "prj_1", "--data-file", "@FILE@"}, file: `{"anomaly_threshold":7}`, method: "PUT", uri: prj + "/waf", body: `{"anomaly_threshold":7}`},
	{spec: "waf exclusion-add", args: []string{"waf", "exclusion-add", "--org", "org_1", "--project", "prj_1", "--rule-id", "941100", "--path-prefix", "/api/posts", "--target", "ARGS:content"}, method: "POST", uri: prj + "/waf/exclusions", body: `{"rule_id":941100,"path_prefix":"/api/posts","target":"ARGS:content"}`},
	{spec: "waf exclusion-remove", args: []string{"waf", "exclusion-remove", "--org", "org_1", "--project", "prj_1", "--exclusion", "wfx_1"}, method: "DELETE", uri: prj + "/waf/exclusions/wfx_1"},
	{spec: "waf events", args: []string{"waf", "events", "--org", "org_1", "--project", "prj_1", "--action", "block", "--rule-id", "941100", "--limit", "20"}, method: "GET", uri: prj + "/waf/events?action=block&limit=20&rule_id=941100"},
	{spec: "waf events", args: []string{"waf", "events", "--org", "org_1", "--project", "prj_1"}, env: map[string]string{"BERTH_SERVICE": "svc_9", "BERTH_ENV": "env_9"}, method: "GET", uri: prj + "/waf/events"},
	{spec: "waf events", args: []string{"waf", "events", "--org", "org_1", "--project", "prj_1", "--service-id", "svc_1", "--env-id", "env_1"}, method: "GET", uri: prj + "/waf/events?env=env_1&service=svc_1"},
	{spec: "waf stats", args: []string{"waf", "stats", "--org", "org_1", "--project", "prj_1"}, method: "GET", uri: prj + "/waf/stats"},

	{spec: "script list", args: []string{"script", "list", "--org", "org_1", "--project", "prj_1"}, method: "GET", uri: prj + "/scripts"},
	{spec: "script create", args: []string{"script", "create", "--org", "org_1", "--project", "prj_1", "--name", "gate", "--kind", "request", "--source-file", "@FILE@"}, file: "export default () => ({action: 'allow'})", method: "POST", uri: prj + "/scripts", body: `{"name":"gate","kind":"request","source":"export default () => ({action: 'allow'})"}`},
	{spec: "script bind", args: []string{"script", "bind", "--org", "org_1", "--project", "prj_1", "--kind", "request", "--version", "jsv_1", "--fail-closed", "--revision", "2"}, method: "PUT", uri: prj + "/scripts/bindings/request", body: `{"version_id":"jsv_1","fail_closed":true,"revision":2}`},
	{spec: "script bind", args: []string{"script", "bind", "--org", "org_1", "--project", "prj_1", "--kind", "deploy", "--version", ""}, method: "PUT", uri: prj + "/scripts/bindings/deploy", body: `{"version_id":""}`},
	{spec: "script test", args: []string{"script", "test", "--org", "org_1", "--project", "prj_1", "--kind", "deploy", "--source", "export default () => ({allow: true})", "--input", `{"branch":"main"}`}, method: "POST", uri: prj + "/scripts/test", body: `{"kind":"deploy","source":"export default () => ({allow: true})","input":{"branch":"main"}}`},
	{spec: "script webhooks", args: []string{"script", "webhooks", "--org", "org_1", "--project", "prj_1"}, method: "GET", uri: prj + "/scripts/webhooks"},
	{spec: "script webhook-create", args: []string{"script", "webhook-create", "--org", "org_1", "--project", "prj_1", "--service", "svc_1", "--env", "env_1", "--secret-file", "@FILE@"}, file: "0123456789abcdef0123456789abcdef\n", method: "POST", uri: prj + "/scripts/webhooks", body: `{"service_id":"svc_1","environment_id":"env_1","secret":"0123456789abcdef0123456789abcdef"}`},
	{spec: "script webhook-delete", args: []string{"script", "webhook-delete", "--org", "org_1", "--project", "prj_1", "--webhook", "jsw_1"}, method: "DELETE", uri: prj + "/scripts/webhooks/jsw_1"},
	{spec: "script notification-list", args: []string{"script", "notification-list", "--org", "org_1"}, method: "GET", uri: org + "/notifications/scripts"},
	{spec: "script notification-create", args: []string{"script", "notification-create", "--org", "org_1", "--name", "short", "--source", "export default (e) => ({title: e.event, message: ''})"}, method: "POST", uri: org + "/notifications/scripts", body: `{"name":"short","source":"export default (e) => ({title: e.event, message: ''})","kind":"notification"}`},
	{spec: "script notification-bind", args: []string{"script", "notification-bind", "--org", "org_1", "--version", "jsv_2"}, method: "PUT", uri: org + "/notifications/scripts/binding", body: `{"version_id":"jsv_2"}`},
	{spec: "script notification-test", args: []string{"script", "notification-test", "--org", "org_1", "--source", "export default () => ({title: 't', message: 'm'})", "--input", `{}`}, method: "POST", uri: org + "/notifications/scripts/test", body: `{"source":"export default () => ({title: 't', message: 'm'})","input":{},"kind":"notification"}`},

	// validation
	{args: []string{"waf", "set", "--org", "org_1", "--project", "prj_1"}, errContains: "one of the setting flags"},
	{args: []string{"waf", "exclusion-add", "--org", "org_1", "--project", "prj_1"}, errContains: "--rule-id is required"},
	{args: []string{"script", "create", "--org", "org_1", "--project", "prj_1", "--name", "gate", "--kind", "request"}, errContains: "--source or --source-file is required"},
	{args: []string{"script", "create", "--org", "org_1", "--project", "prj_1", "--name", "gate", "--kind", "request", "--source", "x", "--source-file", "@FILE@"}, file: "y", errContains: "--source and --source-file are exclusive"},
	{args: []string{"script", "bind", "--org", "org_1", "--project", "prj_1", "--kind", "request"}, errContains: "--version is required"},
}
