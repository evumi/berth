package cli

const org = "/api/v1/orgs/org_1"

var coreCases = []specCase{
	{spec: "whoami", args: []string{"whoami"}, method: "GET", uri: "/api/v1/me"},

	{spec: "org get", args: []string{"org", "get", "--org", "org_1"}, method: "GET", uri: org + "/"},
	{spec: "org quota", args: []string{"org", "quota", "--org", "org_1"}, method: "GET", uri: org + "/quota"},
	{spec: "org update", args: []string{"org", "update", "--org", "org_1", "--name", "Acme", "--max-memory-mb", "8192", "--terminal-for-members=false"}, method: "PATCH", uri: org + "/", body: `{"name":"Acme","max_memory_mb":8192,"terminal_for_members":false}`},
	{spec: "org members", args: []string{"org", "members", "--org", "org_1"}, method: "GET", uri: org + "/members"},
	{spec: "org member-add", args: []string{"org", "member-add", "--org", "org_1", "--email", "a@example.com", "--role", "member"}, method: "POST", uri: org + "/members", body: `{"email":"a@example.com","role":"member"}`},
	{spec: "org member-role", args: []string{"org", "member-role", "--org", "org_1", "--user", "usr_1", "--role", "owner"}, method: "PATCH", uri: org + "/members/usr_1", body: `{"role":"owner"}`},
	{spec: "org member-remove", args: []string{"org", "member-remove", "--org", "org_1", "--user", "usr_1"}, method: "DELETE", uri: org + "/members/usr_1"},
	{spec: "org invitations", args: []string{"org", "invitations", "--org", "org_1"}, method: "GET", uri: org + "/invitations"},
	{spec: "org invite", args: []string{"org", "invite", "--org", "org_1", "--email", "b@example.com", "--role", "viewer", "--send-email"}, method: "POST", uri: org + "/invitations", body: `{"email":"b@example.com","role":"viewer","send_email":true}`},
	{spec: "org invite-renew", args: []string{"org", "invite-renew", "--org", "org_1", "--invitation", "inv_1"}, method: "POST", uri: org + "/invitations/inv_1/renew", body: `{}`},
	{spec: "org invite-renew", args: []string{"org", "invite-renew", "--org", "org_1", "--invitation", "inv_1", "--send-email"}, method: "POST", uri: org + "/invitations/inv_1/renew", body: `{"send_email":true}`},
	{spec: "org invite-revoke", args: []string{"org", "invite-revoke", "--org", "org_1", "--invitation", "inv_1"}, method: "DELETE", uri: org + "/invitations/inv_1"},
	{spec: "org audit", args: []string{"org", "audit", "--org", "org_1", "--limit", "10", "--before", "cur"}, method: "GET", uri: org + "/audit?before=cur&limit=10"},
	{spec: "org notifications", args: []string{"org", "notifications", "--org", "org_1"}, method: "GET", uri: org + "/notifications"},
	{spec: "org notifications-set", args: []string{"org", "notifications-set", "--org", "org_1", "--language", "en", "--items", `[{"kind":"webhook","url":"https://h.example/x","events":["deploy.failed"]}]`}, method: "PUT", uri: org + "/notifications", body: `{"language":"en","items":[{"kind":"webhook","url":"https://h.example/x","events":["deploy.failed"]}]}`},
	{spec: "org backup-target", args: []string{"org", "backup-target", "--org", "org_1"}, method: "GET", uri: org + "/backup-target"},
	{spec: "org backup-target-set", args: []string{"org", "backup-target-set", "--org", "org_1", "--endpoint", "https://s3.example", "--bucket", "b", "--access-key", "ak", "--secret-key", "sk", "--retention-days", "14"}, method: "PUT", uri: org + "/backup-target", body: `{"endpoint":"https://s3.example","bucket":"b","access_key":"ak","secret_key":"sk","retention_days":14}`},
	{spec: "org backup-target-delete", args: []string{"org", "backup-target-delete", "--org", "org_1"}, method: "DELETE", uri: org + "/backup-target"},

	{spec: "project list", args: []string{"project", "list", "--org", "org_1"}, method: "GET", uri: org + "/projects"},
	{spec: "project get", args: []string{"project", "get", "--org", "org_1", "--project", "prj_1"}, method: "GET", uri: org + "/projects/prj_1"},
	{spec: "project create", args: []string{"project", "create", "--org", "org_1", "--name", "shop"}, method: "POST", uri: org + "/projects", body: `{"name":"shop"}`},
	{spec: "project update", args: []string{"project", "update", "--org", "org_1", "--project", "prj_1", "--preview-copy-keys", "A,B", "--previews-enabled=false", "--protection", `{"previews":true}`}, method: "PATCH", uri: org + "/projects/prj_1", body: `{"preview_copy_keys":["A","B"],"previews_enabled":false,"protection":{"previews":true}}`},
	{spec: "project update", args: []string{"project", "update", "--org", "org_1", "--project", "prj_1", "--data-file", "@FILE@", "--name", "renamed"}, file: `{"preview_idle_hours":48}`, method: "PATCH", uri: org + "/projects/prj_1", body: `{"preview_idle_hours":48,"name":"renamed"}`},
	{spec: "project delete", args: []string{"project", "delete", "--org", "org_1", "--project", "prj_1"}, method: "DELETE", uri: org + "/projects/prj_1"},
	{spec: "project https", args: []string{"project", "https", "--org", "org_1", "--project", "prj_1"}, method: "GET", uri: org + "/projects/prj_1/https"},
	{spec: "project api-tokens", args: []string{"project", "api-tokens", "--org", "org_1", "--project", "prj_1"}, method: "GET", uri: org + "/projects/prj_1/api-tokens"},
	{spec: "project compose", args: []string{"project", "compose", "--org", "org_1", "--project", "prj_1", "--dry-run", "1", "--compose-yaml", "services: {}"}, method: "POST", uri: org + "/projects/prj_1/compose?dry_run=1", body: `{"compose_yaml":"services: {}"}`},
	{spec: "project install-template", args: []string{"project", "install-template", "--org", "org_1", "--project", "prj_1", "--template", "tpl_1", "--variables", `{"K":"v"}`}, method: "POST", uri: org + "/projects/prj_1/templates/tpl_1", body: `{"variables":{"K":"v"}}`},
	{spec: "project install-template", args: []string{"project", "install-template", "--org", "org_1", "--project", "prj_1", "--template", "tpl_1"}, method: "POST", uri: org + "/projects/prj_1/templates/tpl_1", body: `{}`},
	{spec: "template list", args: []string{"template", "list"}, method: "GET", uri: "/api/v1/templates"},

	{spec: "environment list", args: []string{"environment", "list", "--org", "org_1", "--project", "prj_1"}, method: "GET", uri: org + "/projects/prj_1/environments"},
	{spec: "preview approve", args: []string{"preview", "approve", "--org", "org_1", "--env", "env_1"}, method: "POST", uri: org + "/environments/env_1/approve", body: `{}`},
	{spec: "preview approve", args: []string{"preview", "approve", "--org", "org_1", "--env", "env_1", "--head-sha", "abcdef0"}, method: "POST", uri: org + "/environments/env_1/approve", body: `{"head_sha":"abcdef0"}`},
	{spec: "preview resume", args: []string{"preview", "resume", "--org", "org_1", "--env", "env_1"}, method: "POST", uri: org + "/environments/env_1/resume"},
	{spec: "preview share-links", args: []string{"preview", "share-links", "--org", "org_1", "--env", "env_1"}, method: "GET", uri: org + "/environments/env_1/share-links"},
	{spec: "preview share", args: []string{"preview", "share", "--org", "org_1", "--env", "env_1", "--ttl-hours", "48"}, method: "POST", uri: org + "/environments/env_1/share-links", body: `{"ttl_hours":48}`},
	{spec: "preview unshare", args: []string{"preview", "unshare", "--org", "org_1", "--share", "shr_1"}, method: "DELETE", uri: org + "/share-links/shr_1"},

	// validation
	{args: []string{"project", "create", "--org", "org_1"}, errContains: "--name is required"},
	{args: []string{"project", "list", "--org", "../other"}, errContains: "--org"},
	{args: []string{"org", "member-add", "--org", "org_1", "--email", "x@y"}, errContains: "--role is required"},
	{args: []string{"project", "update", "--org", "org_1", "--project", "prj_1", "--protection", "{nope"}, errContains: "valid JSON"},
}
