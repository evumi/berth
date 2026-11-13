package cli

const prj = org + "/projects/prj_1"

var dataCases = []specCase{
	{spec: "database catalog", args: []string{"database", "catalog"}, method: "GET", uri: "/api/v1/database-catalog"},
	{spec: "database shared", args: []string{"database", "shared", "--org", "org_1", "--exclude-project", "prj_1"}, method: "GET", uri: org + "/shared-databases?project=prj_1"},
	{spec: "database connection", args: []string{"database", "connection", "--org", "org_1", "--service", "svc_1", "--env", "env_1"}, method: "GET", uri: svc + "/connection?environment=env_1"},
	{spec: "database reveal", args: []string{"database", "reveal", "--org", "org_1", "--service", "svc_1"}, method: "POST", uri: svc + "/connection/reveal"},
	{spec: "database external-access", args: []string{"database", "external-access", "--org", "org_1", "--service", "svc_1", "--enabled", "--port", "25432", "--allow-cidrs", "1.2.3.0/24,10.0.0.0/8", "--tls"}, method: "PUT", uri: svc + "/external-access", body: `{"enabled":true,"port":25432,"allow_cidrs":["1.2.3.0/24","10.0.0.0/8"],"tls":true}`},
	{spec: "database external-access", args: []string{"database", "external-access", "--org", "org_1", "--service", "svc_1", "--enabled=false"}, method: "PUT", uri: svc + "/external-access", body: `{"enabled":false}`},
	{spec: "database external-access", args: []string{"database", "external-access", "--org", "org_1", "--service", "svc_1", "--enabled", "--tls-issuer", "platform"}, method: "PUT", uri: svc + "/external-access", body: `{"enabled":true,"tls_issuer":"platform"}`},
	{spec: "database ca", args: []string{"database", "ca", "--org", "org_1", "--service", "svc_1"}, method: "GET", uri: svc + "/external-access/ca.pem"},
	{spec: "database external-dns-check", args: []string{"database", "external-dns-check", "--org", "org_1", "--service", "svc_1"}, method: "POST", uri: svc + "/external-access/dns-check"},
	{spec: "database members", args: []string{"database", "members", "--org", "org_1", "--service", "svc_1"}, method: "GET", uri: svc + "/members"},
	{spec: "database browse", args: []string{"database", "browse", "--org", "org_1", "--service", "svc_1", "--env", "env_1"}, method: "POST", uri: svc + "/data?environment=env_1", body: `{}`},
	{spec: "database browse", args: []string{"database", "browse", "--org", "org_1", "--service", "svc_1", "--collection", "users", "--offset", "40"}, method: "POST", uri: svc + "/data", body: `{"collection":"users","offset":40}`},
	{spec: "database query", args: []string{"database", "query", "--org", "org_1", "--service", "svc_1", "--sql", "select 1"}, method: "POST", uri: svc + "/query", body: `{"sql":"select 1"}`},
	{spec: "database query", args: []string{"database", "query", "--org", "org_1", "--service", "svc_1", "--sql", "delete from t", "--mode", "write", "--confirm-write"}, method: "POST", uri: svc + "/query", body: `{"sql":"delete from t","mode":"write","confirm_write":true}`},

	{spec: "cron jobs", args: []string{"cron", "jobs", "--org", "org_1", "--project", "prj_1", "--env", "env_1"}, method: "GET", uri: prj + "/cron/jobs?environment=env_1"},
	{spec: "cron create", args: []string{"cron", "create", "--org", "org_1", "--project", "prj_1", "--service", "svc_1", "--name", "nightly", "--schedule", "0 3 * * *", "--command", "node,cleanup.js", "--timeout-seconds", "60"}, method: "POST", uri: prj + "/cron/jobs",
		body: `{"service_id":"svc_1","name":"nightly","schedule":"0 3 * * *","target":{"kind":"command","command":["node","cleanup.js"]},"timeout_seconds":60}`},
	{spec: "cron create", args: []string{"cron", "create", "--org", "org_1", "--project", "prj_1", "--service", "svc_1", "--name", "digest", "--schedule", "@hourly", "--path", "/api/cron", "--http-method", "GET", "--previews"}, method: "POST", uri: prj + "/cron/jobs",
		body: `{"service_id":"svc_1","name":"digest","schedule":"@hourly","target":{"kind":"http","method":"GET","path":"/api/cron"},"previews":true}`},
	{spec: "cron update", args: []string{"cron", "update", "--org", "org_1", "--project", "prj_1", "--job", "job_1", "--enabled=false"}, method: "PATCH", uri: prj + "/cron/jobs/job_1", body: `{"enabled":false}`},
	{spec: "cron update", args: []string{"cron", "update", "--org", "org_1", "--project", "prj_1", "--job", "job_1", "--path", "/v2/cron"}, method: "PATCH", uri: prj + "/cron/jobs/job_1", body: `{"target":{"kind":"http","method":"POST","path":"/v2/cron"}}`},
	{spec: "cron delete", args: []string{"cron", "delete", "--org", "org_1", "--project", "prj_1", "--job", "job_1"}, method: "DELETE", uri: prj + "/cron/jobs/job_1"},
	{spec: "cron run", args: []string{"cron", "run", "--org", "org_1", "--project", "prj_1", "--job", "job_1"}, method: "POST", uri: prj + "/cron/jobs/job_1/run", body: `{}`},
	{spec: "cron run", args: []string{"cron", "run", "--org", "org_1", "--project", "prj_1", "--job", "job_1", "--env", "env_1"}, method: "POST", uri: prj + "/cron/jobs/job_1/run", body: `{"environment_id":"env_1"}`},
	{spec: "cron runs", args: []string{"cron", "runs", "--org", "org_1", "--project", "prj_1", "--job", "job_1", "--limit", "3"}, method: "GET", uri: prj + "/cron/jobs/job_1/runs?limit=3"},
	{spec: "cron run-get", args: []string{"cron", "run-get", "--org", "org_1", "--project", "prj_1", "--run", "run_1"}, method: "GET", uri: prj + "/cron/runs/run_1"},
	{spec: "cron run-log", args: []string{"cron", "run-log", "--org", "org_1", "--project", "prj_1", "--run", "run_1"}, method: "GET", uri: prj + "/cron/runs/run_1/log"},
	{spec: "cron run-cancel", args: []string{"cron", "run-cancel", "--org", "org_1", "--project", "prj_1", "--run", "run_1"}, method: "POST", uri: prj + "/cron/runs/run_1/cancel"},
	{spec: "cron schedule", args: []string{"cron", "schedule", "--org", "org_1", "--project", "prj_1", "--expr", "*/15 * * * *", "--count", "3"}, method: "GET", uri: prj + "/cron/schedule?count=3&expr=%2A%2F15+%2A+%2A+%2A+%2A"},

	{spec: "kv list", args: []string{"kv", "list", "--org", "org_1", "--project", "prj_1", "--env", "env_1", "--prefix", "user:", "--limit", "10"}, method: "GET", uri: penv + "/kv?limit=10&prefix=user%3A"},
	{spec: "kv get", args: []string{"kv", "get", "--org", "org_1", "--project", "prj_1", "--env", "env_1", "--key", "user/1"}, method: "GET", uri: penv + "/kv/user%2F1"},
	{spec: "kv set", args: []string{"kv", "set", "--org", "org_1", "--project", "prj_1", "--env", "env_1", "--key", "flag", "--value", "on"}, method: "PUT", uri: penv + "/kv/flag", body: `{"value":"on","encoding":"utf8","ttl_seconds":0}`},
	{spec: "kv set", args: []string{"kv", "set", "--org", "org_1", "--project", "prj_1", "--env", "env_1", "--key", "blob", "--value", "AAEC", "--encoding", "base64", "--ttl-seconds", "60"}, method: "PUT", uri: penv + "/kv/blob", body: `{"value":"AAEC","encoding":"base64","ttl_seconds":60}`},
	{spec: "kv delete", args: []string{"kv", "delete", "--org", "org_1", "--project", "prj_1", "--env", "env_1", "--key", "flag"}, method: "DELETE", uri: penv + "/kv/flag"},

	{spec: "capability list", args: []string{"capability", "list", "--org", "org_1", "--project", "prj_1"}, method: "GET", uri: prj + "/capabilities"},
	{spec: "capability set", args: []string{"capability", "set", "--org", "org_1", "--project", "prj_1", "--capability", "cron", "--enabled"}, method: "PUT", uri: prj + "/capabilities/cron", body: `{"enabled":true}`},
	{spec: "capability set", args: []string{"capability", "set", "--org", "org_1", "--project", "prj_1", "--capability", "kv", "--enabled=false", "--confirm", "shop"}, method: "PUT", uri: prj + "/capabilities/kv", body: `{"enabled":false,"confirm":"shop"}`},
	{spec: "capability reset-preview", args: []string{"capability", "reset-preview", "--org", "org_1", "--project", "prj_1", "--capability", "kv", "--confirm", "shop"}, method: "POST", uri: prj + "/capabilities/kv/reset-preview", body: `{"confirm":"shop","scope":"preview"}`},

	// validation
	{args: []string{"database", "external-access", "--org", "org_1", "--service", "svc_1", "--port", "1"}, errContains: "--enabled"},
	{args: []string{"database", "external-access", "--org", "org_1", "--service", "svc_1", "--enabled", "--tls-issuer", "nope"}, errContains: "--tls-issuer must be self_signed or platform"},
	{args: []string{"database", "query", "--org", "org_1", "--service", "svc_1"}, errContains: "--sql is required"},
	{args: []string{"cron", "create", "--org", "org_1", "--project", "prj_1", "--service", "svc_1", "--name", "n", "--schedule", "@daily"}, errContains: "--command or --path is required"},
	{args: []string{"cron", "create", "--org", "org_1", "--project", "prj_1", "--service", "svc_1", "--name", "n", "--schedule", "@daily", "--command", "a", "--path", "/b"}, errContains: "exclusive"},
	{args: []string{"cron", "update", "--org", "org_1", "--project", "prj_1", "--job", "job_1", "--http-method", "GET"}, errContains: "needs --path"},
	{args: []string{"kv", "set", "--org", "org_1", "--project", "prj_1", "--env", "env_1", "--key", "k"}, errContains: "--value is required"},
	{args: []string{"kv", "get", "--org", "org_1", "--project", "prj_1", "--env", "env_1"}, errContains: "--key"},
	{args: []string{"capability", "set", "--org", "org_1", "--project", "prj_1", "--capability", "kv"}, errContains: "--enabled"},
	{args: []string{"capability", "reset-preview", "--org", "org_1", "--project", "prj_1", "--capability", "kv"}, errContains: "--confirm is required"},
}
