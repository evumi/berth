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
	{spec: "registry create", args: []string{"registry", "create", "--org", "org_1", "--name", "ghcr", "--host", "ghcr.io", "--username", "u", "--password", "p"}, method: "POST", uri: org + "/registry-credentials", body: `{"name":"ghcr","registry":"ghcr.io","username":"u","password":"p"}`},
	{spec: "registry update", args: []string{"registry", "update", "--org", "org_1", "--credential", "cred_1", "--data-file", "@FILE@"}, file: `{"name":"ghcr","registry":"ghcr.io","username":"u2","password":"p2"}`, method: "PUT", uri: org + "/registry-credentials/cred_1", body: `{"name":"ghcr","registry":"ghcr.io","username":"u2","password":"p2"}`},
	{spec: "registry delete", args: []string{"registry", "delete", "--org", "org_1", "--credential", "cred_1"}, method: "DELETE", uri: org + "/registry-credentials/cred_1"},

	{spec: "https status", args: []string{"https", "status", "--org", "org_1", "--project", "prj_1"}, method: "GET", uri: prj + "/https"},
	{spec: "https provider", args: []string{"https", "provider", "--org", "org_1", "--project", "prj_1", "--name", "cf", "--kind", "cloudflare", "--token", "t"}, method: "PUT", uri: prj + "/https/providers", body: `{"name":"cf","kind":"cloudflare","token":"t"}`},
	{spec: "https provider-test", args: []string{"https", "provider-test", "--org", "org_1", "--project", "prj_1", "--provider", "prov_1"}, method: "POST", uri: prj + "/https/providers/prov_1/test"},
	{spec: "https request", args: []string{"https", "request", "--org", "org_1", "--project", "prj_1", "--provider", "prov_1", "--names", "a.example.com,b.example.com"}, method: "POST", uri: prj + "/https/certificates", body: `{"provider_id":"prov_1","names":["a.example.com","b.example.com"]}`},
	{spec: "https retry", args: []string{"https", "retry", "--org", "org_1", "--project", "prj_1", "--certificate", "cert_1"}, method: "POST", uri: prj + "/https/certificates/cert_1/retry"},

	// validation
	{args: []string{"https", "request", "--org", "org_1", "--project", "prj_1", "--provider", "prov_1"}, errContains: "--names is required"},
	{args: []string{"github", "disconnect", "--org", "org_1"}, errContains: "--installation"},
}
