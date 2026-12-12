package catalog

import (
	"errors"
	"strings"
)

var coreSpecs = []*spec{
	{name: "whoami", use: "Show your account and authorized organizations", method: "GET", path: "/me", scope: "account:read"},

	// ---- org ----
	{name: "org get", use: "Show the organization", method: "GET", path: orgP + "/", scope: "org:read"},
	{name: "org quota", use: "Effective limits, usage and cluster capacity", method: "GET", path: orgP + "/quota", scope: "org:read"},
	{name: "org regions", use: "Node regions services can deploy to, with available workers", method: "GET", path: orgP + "/regions", scope: "services:read"},
	{name: "org update", use: "Rename or change settings (quota fields need a platform admin)", method: "PATCH", path: orgP + "/", scope: "org:admin", dataFile: true,
		body: []field{str("name", "name", "New name"), boolean("terminal-for-members", "terminal_for_members", "Let members open terminals"),
			num("max-services", "max_services", "Quota: services excluding static sites (0 inherits)"),
			num("max-static-sites", "max_static_sites", "Quota: static sites (0 inherits)"),
			num("max-static-mb", "max_static_mb", "Quota: static storage in MiB (0 inherits)"),
			num("max-memory-mb", "max_memory_mb", "Quota: memory (MiB)"), num("max-cpu-milli", "max_cpu_milli", "Quota: CPU (milli)"), num("max-previews", "max_previews", "Quota: previews"), num("max-public-ports", "max_public_ports", "Quota: public TCP/UDP ports"),
			num("max-sandboxes", "max_sandboxes", "Quota: active sandboxes"), num("max-sandbox-cpu-milli", "max_sandbox_cpu_milli", "Quota: active sandbox CPU (milli)"), num("max-sandbox-memory-mb", "max_sandbox_memory_mb", "Quota: active sandbox memory (MiB)")}},
	{name: "org members", use: "List members", method: "GET", path: orgP + "/members", scope: "org:read"},
	{name: "org member-add", use: "Add an existing user", method: "POST", path: orgP + "/members", scope: "org:admin", dataFile: true,
		body: []field{req("email", "email", "User email"), req("role", "role", "owner, eng, qa or viewer"),
			str("access-scope", "access_scope", "all_projects (default) or selected_projects"),
			raw("project-grants", "project_grants", "JSON array [{project_id, role}]")}},
	{name: "org member-role", use: "Change a member's role or project access scope", method: "PATCH", path: orgP + "/members/{user}", scope: "org:admin",
		body: []field{str("role", "role", "owner, eng, qa or viewer"), str("access-scope", "access_scope", "all_projects or selected_projects")}},
	{name: "org member-remove", use: "Remove a member", method: "DELETE", path: orgP + "/members/{user}", scope: "org:admin"},
	{name: "org invitations", use: "List pending and expired invitations", method: "GET", path: orgP + "/invitations", scope: "org:admin"},
	{name: "org invite", use: "Invite by email", method: "POST", path: orgP + "/invitations", scope: "org:admin", dataFile: true,
		body: []field{req("email", "email", "Email"), req("role", "role", "owner, eng, qa or viewer"),
			str("access-scope", "access_scope", "all_projects (default) or selected_projects"),
			raw("project-grants", "project_grants", "JSON array [{project_id, role}]"),
			boolean("send-email", "send_email", "Send the invitation email")}},
	{name: "org invite-renew", use: "Renew an invitation link", method: "POST", path: orgP + "/invitations/{invitation}/renew", scope: "org:admin", emptyObject: true,
		body: []field{boolean("send-email", "send_email", "Send the invitation email")}},
	{name: "org invite-revoke", use: "Revoke an invitation", method: "DELETE", path: orgP + "/invitations/{invitation}", scope: "org:admin"},
	{name: "org audit", use: "Audit log, newest first", method: "GET", path: orgP + "/audit", scope: "org:admin",
		query: []qparam{q("before", "before", "Cursor from the previous page's next"), q("limit", "limit", "1-200 (default 50)")}},
	{name: "org notifications", use: "Notification channels", method: "GET", path: orgP + "/notifications", scope: "org:read"},
	{name: "org notifications-set", use: "Replace the notification channels (JSON body)", method: "PUT", path: orgP + "/notifications", scope: "org:admin", dataFile: true,
		body: []field{str("language", "language", "zh or en"), raw("items", "items", "JSON array of channels")}},
	{name: "org notifications-test", use: "Send one made-up event to a saved channel now (webhook, Slack, Telegram, Honk, ...) to check that it works", method: "POST", path: orgP + "/notifications/{channel}/test", scope: "org:admin",
		body: []field{req("event", "event", "Event kind, e.g. deployment.failed (the channel need not subscribe to it)"), str("state", "state", "firing, reminder or resolved (alert events only)"), str("format", "format", "text or widget (Telegram only)")}},
	{name: "org release-policy", use: "Default release policy: who may release to production, approvals, freeze windows", method: "GET", path: orgP + "/release-policy", scope: "org:read"},
	{name: "org release-policy-set", use: "Replace the default release policy (the whole policy; --data-file for freezes)", method: "PUT", path: orgP + "/release-policy", scope: "org:admin", dataFile: true, body: releasePolicyFields},
	{name: "org release-policy-delete", use: "Remove the default release policy", method: "DELETE", path: orgP + "/release-policy", scope: "org:admin"},
	{name: "org approvals", use: "Releases of the organization waiting for approval", method: "GET", path: orgP + "/approvals", scope: "services:read", aliases: []string{"approvals"}},
	{name: "org backup-target", use: "Show the S3 backup target", method: "GET", path: orgP + "/backup-target", scope: "org:read"},
	{name: "org backup-target-set", use: "Set the S3 backup target", method: "PUT", path: orgP + "/backup-target", scope: "org:admin", dataFile: true,
		body: []field{str("endpoint", "endpoint", "https endpoint"), str("region", "region", "Region"), str("bucket", "bucket", "Bucket"), str("prefix", "prefix", "Key prefix"),
			str("access-key", "access_key", "Access key"), str("secret-key", "secret_key", "Secret key (omit to keep)"), num("retention-days", "retention_days", "Retention in days"),
			file("encryption-passphrase-file", "_.encryption-passphrase-file", "Read backup encryption passphrase (>=16 chars) from a file (- for stdin)")},
		before: backupPassphraseFromFile("encryption-passphrase-file", "encryption_passphrase", false)},
	{name: "org backup-encryption-set", use: "Configure or rotate the organization's backup encryption passphrase (owner; older key versions stay active for reading historical backups)", method: "POST", path: orgP + "/backup-target/encryption", scope: "org:admin",
		body:   []field{file("passphrase-file", "_.passphrase-file", "Read backup encryption passphrase (>=16 chars) from a file (- for stdin)")},
		before: backupPassphraseFromFile("passphrase-file", "passphrase", true)},
	{name: "org backup-target-delete", use: "Remove the backup target", method: "DELETE", path: orgP + "/backup-target", scope: "org:admin"},
	{name: "org machine-tokens", use: "List active CI/CD machine tokens (owner)", method: "GET", path: orgP + "/machine-tokens", scope: "org:admin"},
	{name: "org machine-token-create", use: "Create a CI/CD machine token (owner; secret is shown once)", method: "POST", path: orgP + "/machine-tokens", scope: "org:admin", dataFile: true,
		body: []field{
			req("name", "name", "Token name (1-64 characters)"),
			req("role", "role", "viewer, qa, or eng (never owner; member aliases eng)"),
			{flag: "scopes", key: "scopes", usage: "Comma-separated allowed scopes (e.g. services:read,deploy)", kind: KindList, required: true},
			{flag: "expires-in-days", key: "expires_in_days", usage: "Token lifetime in days, 1-365", kind: KindInt, required: true},
			str("project", "project_id", "Limit token to one project ID (empty: org-wide)"),
			list("allow-cidrs", "allow_cidrs", "Optional comma-separated CIDR allowlist"),
		}},
	{name: "org machine-token-revoke", use: "Revoke a CI/CD machine token (owner)", method: "DELETE", path: orgP + "/machine-tokens/{token}", scope: "org:admin"},

	// ---- project ----
	{name: "project list", use: "List projects", method: "GET", path: orgP + "/projects", scope: "projects:read", aliases: []string{"projects"}},
	{name: "project get", use: "Show a project", method: "GET", path: projP, scope: "projects:read"},
	{name: "project create", use: "Create a project (with its production environment)", method: "POST", path: orgP + "/projects", scope: "projects:write", body: []field{req("name", "name", "Project name")}},
	{name: "project update", use: "Change name, preview settings, protection or toolbar", method: "PATCH", path: projP, scope: "projects:write", dataFile: true,
		body: []field{str("name", "name", "New name"), boolean("previews-enabled", "previews_enabled", "Deploy pull request previews"), num("preview-idle-hours", "preview_idle_hours", "Archive idle previews after this many hours"),
			list("preview-copy-keys", "preview_copy_keys", "Variables copied into new previews (comma-separated)"), raw("protection", "protection", "JSON {previews, production, forward_user}"), raw("toolbar", "toolbar", "JSON {previews, production}")}},
	{name: "project release-policy", use: "The project's release policy, the one that applies and where it comes from", method: "GET", path: projP + "/release-policy", scope: "projects:read"},
	{name: "project release-policy-set", use: "Replace the project's release policy (the whole policy; it replaces the org default)", method: "PUT", path: projP + "/release-policy", scope: "org:admin", dataFile: true, body: releasePolicyFields},
	{name: "project release-policy-delete", use: "Remove the project's own policy (the org default applies again)", method: "DELETE", path: projP + "/release-policy", scope: "org:admin"},
	{name: "project members", use: "List per-project members and roles (owner or project admin)", method: "GET", path: projP + "/members", scope: "org:read"},
	{name: "project member-set", use: "Grant or update a member's role on this project", method: "PUT", path: projP + "/members", scope: "org:admin",
		body: []field{str("user", "user_id", "User ID"), str("email", "email", "User email"), req("role", "role", "admin, eng, qa or viewer")}},
	{name: "project member-role", use: "Set a specific user's role on this project", method: "PUT", path: projP + "/members/{user}", scope: "org:admin",
		body: []field{req("role", "role", "admin, eng, qa or viewer")}},
	{name: "project member-remove", use: "Remove a member's grant or override on this project", method: "DELETE", path: projP + "/members/{user}", scope: "org:admin"},
	{name: "project delete", use: "Delete a project and every service in it", method: "DELETE", path: projP, scope: "projects:delete"},
	{name: "project https", use: "Project HTTPS certificate status", method: "GET", path: projP + "/https", scope: "projects:read"},
	{name: "project dependencies", use: "Declared service dependencies and dependencies inferred from environment variable host references", method: "GET", path: projP + "/dependencies", scope: "projects:read",
		query: []qparam{q("env", "environment_id", "Environment ID (default production)")}},
	{name: "project dependency-add", use: "Declare an app-to-app dependency within a project (optionally injecting the target internal URL into an env var)", method: "POST", path: projP + "/dependencies", scope: "services:write",
		body: []field{req("source", "source_service_id", "Caller service ID"), req("target", "target_service_id", "Upstream target service ID"), str("env-key", "env_key", "Optional variable key to write the target internal URL into")}},
	{name: "project dependency-remove", use: "Remove a declared app-to-app dependency (any written variable stays)", method: "DELETE", path: projP + "/dependencies/{source}/{target}", scope: "services:write"},
	{name: "project api-tokens", use: "List API tokens (alias of api-token list)", method: "GET", path: projP + "/api-tokens", scope: "projects:read"},
	{name: "project compose", use: "Import a docker-compose file as services", method: "POST", path: projP + "/compose", scope: "projects:write", dataFile: true,
		query: []qparam{q("dry-run", "dry_run", "1 or true to plan without writing")},
		body:  []field{str("compose-yaml", "compose_yaml", "The compose YAML text"), str("repo-url", "repo_url", "Repository for build contexts"), str("branch", "branch", "Branch")}},
	{name: "project install-template", use: "Install a template into the project", method: "POST", path: projP + "/templates/{template}", scope: "projects:write", dataFile: true, emptyObject: true,
		query: []qparam{q("dry-run", "dry_run", "1 or true to plan without writing")},
		body: []field{raw("variables", "variables", "JSON object of template variables"), raw("databases", "databases", "JSON object {ENV_PREFIX: {mode: new|existing, service_id}}"),
			raw("registry-credentials", "registry_credentials", "JSON object {compose service: registry credential ID}")}},
	{name: "project install-custom-template", use: "Install a template from a YAML document that is not in the catalog (platform admin; same validation and installer as install-template)", method: "POST", path: projP + "/custom-template", scope: "platform:admin", dataFile: true,
		query: []qparam{q("dry-run", "dry_run", "1 or true to plan without writing")},
		body: []field{str("template", "template", "The template YAML text (or --template-file)"), file("template-file", "_.template-file", "Read the template YAML from a file (- for stdin)"),
			raw("variables", "variables", "JSON object of template variables"), raw("databases", "databases", "JSON object {ENV_PREFIX: {mode: new|existing, service_id}}"),
			raw("registry-credentials", "registry_credentials", "JSON object {compose service: registry credential ID}"),
			str("variable-environment", "variable_environment", "Environment for variables (default: production)")},
		before: templateSource},
	{name: "template list", use: "List service templates", method: "GET", path: "/templates", scope: "projects:read", aliases: []string{"templates"}},

	// ---- environments and previews ----
	{name: "environment list", use: "List environments (production and previews)", method: "GET", path: projP + "/environments", scope: "projects:read", aliases: []string{"environments"}},
	{name: "preview approve", use: "Approve a fork pull request preview", method: "POST", path: envP + "/approve", scope: "deploy", emptyObject: true,
		body: []field{str("head-sha", "head_sha", "Commit that must be the one waiting for approval")}},
	{name: "preview resume", use: "Resume (wake) an archived or sleeping preview", method: "POST", path: envP + "/resume", scope: "deploy", aliases: []string{"preview wake"}},
	{name: "preview share-links", use: "List share links of a protected environment", method: "GET", path: envP + "/share-links", scope: "projects:read"},
	{name: "preview share", use: "Create a share link (the URL is shown once)", method: "POST", path: envP + "/share-links", scope: "projects:write", emptyObject: true,
		body: []field{num("ttl-hours", "ttl_hours", "1-168 (default 24)")}},
	{name: "preview unshare", use: "Revoke a share link", method: "DELETE", path: orgP + "/share-links/{share}", scope: "projects:write"},
}

// releasePolicyFields are the fields of core.ReleasePolicy a client sets. A PUT replaces the
// whole policy, so a field left out takes its default.
var releasePolicyFields = []field{
	str("deployers", "deployers", "Legacy single deployer threshold: eng/member (default), qa or owner"),
	list("deployer-roles", "deployer_roles", "Roles that may release to production (comma-separated: owner, eng, qa)"),
	num("required-approvals", "required_approvals", "0-3: approvals a release needs before it starts"),
	str("approvers", "approvers", "Legacy single approver threshold: owner (default), eng/member or qa"),
	list("approver-roles", "approver_roles", "Roles that may approve production releases (comma-separated: owner, eng, qa)"),
	boolean("forbid-self-approval", "forbid_self_approval", "The user who created a release cannot approve it; someone else must (default false: approvers may approve their own release)"),
	boolean("rollback-needs-approval", "rollback_needs_approval", "Rollbacks need approvals too (freezes never stop one)"),
	num("approval-timeout-hours", "approval_timeout_hours", "1-168 (default 24): cancel a release nobody decided on"),
	raw("freezes", "freezes", "JSON array of freeze windows {name, kind once|weekly, start, end, start_day, start_time, end_day, end_time, timezone}"),
}

func backupPassphraseFromFile(flagName, bodyKey string, required bool) func(*invocation) error {
	return func(in *invocation) error {
		scratch, _ := in.body["_"].(map[string]any)
		delete(in.body, "_")
		f, ok := scratch[flagName]
		if !ok {
			if required {
				return errors.New("--" + flagName + " is required")
			}
			return nil
		}
		v, err := load(f, flagName)
		if err != nil {
			return err
		}
		s, ok := v.(string)
		if !ok {
			return errors.New("--" + flagName + ": loader returned no text")
		}
		s = strings.TrimSuffix(strings.TrimSuffix(s, "\n"), "\r")
		in.body[bodyKey] = s
		return nil
	}
}
