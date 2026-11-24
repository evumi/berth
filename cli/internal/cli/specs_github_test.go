package cli

var githubCases = []specCase{
	{spec: "github app", args: []string{"github", "app"}, method: "GET", uri: "/api/v1/github/app"},
	{spec: "github connect", args: []string{"github", "connect", "--org", "org_1"}, method: "POST", uri: org + "/github/connect", body: `{}`},
	{spec: "github connect", args: []string{"github", "connect", "--org", "org_1", "--return-to", "/o/org_1/projects"}, method: "POST", uri: org + "/github/connect", body: `{"return_to":"/o/org_1/projects"}`},
	{spec: "github installations", args: []string{"github", "installations", "--org", "org_1"}, method: "GET", uri: org + "/github/installations"},
	{spec: "github disconnect", args: []string{"github", "disconnect", "--org", "org_1", "--installation", "12345"}, method: "DELETE", uri: org + "/github/installations/12345"},
	{spec: "github repos", args: []string{"github", "repos", "--org", "org_1"}, method: "GET", uri: org + "/github/repos"},

	{spec: "registry list", args: []string{"registry", "list", "--org", "org_1"}, method: "GET", uri: org + "/registry-credentials"},
	{spec: "registry get", args: []string{"registry", "get", "--org", "org_1", "--credential", "cred_1"}, method: "GET", uri: org + "/registry-credentials/cred_1"},
	{spec: "registry create", args: []string{"registry", "create", "--org", "org_1", "--name", "ghcr", "--host", "ghcr.io", "--username", "u", "--password", "p"}, method: "POST", uri: org + "/registry-credentials", body: `{"name":"ghcr","server":"ghcr.io","username":"u","password":"p"}`},
	{spec: "registry update", args: []string{"registry", "update", "--org", "org_1", "--credential", "cred_1", "--data-file", "@FILE@"}, file: `{"name":"ghcr","server":"ghcr.io","username":"u2","password":"p2"}`, method: "PUT", uri: org + "/registry-credentials/cred_1", body: `{"name":"ghcr","server":"ghcr.io","username":"u2","password":"p2"}`},
	{spec: "registry delete", args: []string{"registry", "delete", "--org", "org_1", "--credential", "cred_1"}, method: "DELETE", uri: org + "/registry-credentials/cred_1"},
	{spec: "registry check", args: []string{"registry", "check", "--org", "org_1", "--image", "ghcr.io/acme/app:1"}, method: "POST", uri: org + "/registry/check", body: `{"image":"ghcr.io/acme/app:1"}`},

	// ---- organization https ----
	{spec: "https get", args: []string{"https", "get", "--org", "org_1"}, method: "GET", uri: org + "/https/"},
	{spec: "https provider-set", args: []string{"https", "provider-set", "--org", "org_1", "--name", "cf", "--kind", "cloudflare", "--token", "t"}, method: "PUT", uri: org + "/https/providers", body: `{"name":"cf","kind":"cloudflare","token":"t"}`},
	{spec: "https provider-set", args: []string{"https", "provider-set", "--org", "org_1", "--name", "bd", "--kind", "baiducloud", "--key-id", "k", "--key-secret", "s", "--ttl", "600", "--propagation-timeout", "180"}, method: "PUT", uri: org + "/https/providers", body: `{"name":"bd","kind":"baiducloud","key_id":"k","key_secret":"s","ttl":600,"propagation_timeout":180}`},
	{spec: "https provider-set", args: []string{"https", "provider-set", "--org", "org_1", "--name", "cf", "--kind", "cloudflare", "--token-file", "@FILE@"}, file: "t-from-file", method: "PUT", uri: org + "/https/providers", body: `{"name":"cf","kind":"cloudflare","token":"t-from-file"}`},
	{spec: "https provider-test", args: []string{"https", "provider-test", "--org", "org_1", "--provider", "prov_1"}, method: "POST", uri: org + "/https/providers/prov_1/test"},
	{spec: "https request", args: []string{"https", "request", "--org", "org_1", "--provider", "prov_1", "--names", "a.example.com,b.example.com"}, method: "POST", uri: org + "/https/certificates", body: `{"provider_id":"prov_1","names":["a.example.com","b.example.com"]}`},
	{spec: "https request", args: []string{"https", "request", "--org", "org_1", "--names", "a.example.com", "--project", "prj_1"}, method: "POST", uri: org + "/https/certificates", body: `{"names":["a.example.com"],"project_id":"prj_1"}`},
	{spec: "https retry", args: []string{"https", "retry", "--org", "org_1", "--certificate", "cert_1"}, method: "POST", uri: org + "/https/certificates/cert_1/retry"},
	{spec: "https certificate-provider", args: []string{"https", "certificate-provider", "--org", "org_1", "--certificate", "cert_1", "--provider", "prov_2"}, method: "PUT", uri: org + "/https/certificates/cert_1/provider", body: `{"provider_id":"prov_2"}`},
	{spec: "https provider-delete", args: []string{"https", "provider-delete", "--org", "org_1", "--provider", "prov_1"}, method: "DELETE", uri: org + "/https/providers/prov_1"},
	{spec: "https provider-delete", args: []string{"https", "provider-delete", "--org", "org_1", "--provider", "prov_1", "--replace-with", "prov_2"}, method: "DELETE", uri: org + "/https/providers/prov_1?replace_with=prov_2"},

	// ---- deprecated: per-project alias ----
	{spec: "https project-status", args: []string{"https", "project-status", "--org", "org_1", "--project", "prj_1"}, method: "GET", uri: prj + "/https"},
	{spec: "https project-provider", args: []string{"https", "project-provider", "--org", "org_1", "--project", "prj_1", "--name", "cf", "--kind", "cloudflare", "--token", "t"}, method: "PUT", uri: prj + "/https/providers", body: `{"name":"cf","kind":"cloudflare","token":"t"}`},
	{spec: "https project-provider-test", args: []string{"https", "project-provider-test", "--org", "org_1", "--project", "prj_1", "--provider", "prov_1"}, method: "POST", uri: prj + "/https/providers/prov_1/test"},
	{spec: "https project-request", args: []string{"https", "project-request", "--org", "org_1", "--project", "prj_1", "--provider", "prov_1", "--names", "a.example.com,b.example.com"}, method: "POST", uri: prj + "/https/certificates", body: `{"provider_id":"prov_1","names":["a.example.com","b.example.com"]}`},
	{spec: "https project-retry", args: []string{"https", "project-retry", "--org", "org_1", "--project", "prj_1", "--certificate", "cert_1"}, method: "POST", uri: prj + "/https/certificates/cert_1/retry"},

	// validation
	{args: []string{"https", "request", "--org", "org_1", "--provider", "prov_1"}, errContains: "--names is required"},
	{args: []string{"https", "provider-set", "--org", "org_1", "--name", "cf", "--kind", "cloudflare", "--token", "t", "--token-file", "@FILE@"}, file: "t2", errContains: "--token and --token-file are exclusive"},
	{args: []string{"https", "project-request", "--org", "org_1", "--project", "prj_1", "--provider", "prov_1"}, errContains: "--names is required"},
	{args: []string{"github", "disconnect", "--org", "org_1"}, errContains: "--installation"},
}
