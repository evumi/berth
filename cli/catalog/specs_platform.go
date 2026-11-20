package catalog

import "errors"

var platformSpecs = []*spec{
	// ---- nodes (platform admin) ----
	{name: "node list", use: "List nodes", method: "GET", path: "/nodes/", scope: "platform:admin", aliases: []string{"nodes"}},
	{name: "node resources", use: "Cluster planning totals and per-node resources", method: "GET", path: "/nodes/resources", scope: "platform:admin"},
	{name: "node metrics", use: "Node memory, one point per minute", method: "GET", path: nodeP + "/metrics", scope: "platform:admin", query: []qparam{q("since", "since", "RFC 3339 start (default 1 h ago)")}},
	{name: "node update", use: "Scheduling flags and public address", method: "PATCH", path: nodeP, scope: "platform:admin",
		body: []field{str("public-address", "public_address", "IP or DNS name (\"\" clears)"), boolean("worker", "worker", "Runs instances"), boolean("builder", "builder", "Preferred for builds"), boolean("cordoned", "cordoned", "No new work")},
		before: func(in *invocation) error {
			if len(in.body) == 0 {
				return errors.New("one of --public-address, --worker, --builder or --cordoned is required")
			}
			return nil
		}},
	{name: "node drain", use: "Cordon and move stateless services away", method: "POST", path: nodeP + "/drain", scope: "platform:admin"},
	{name: "node offline", use: "Take a node out of service (moves its workloads)", method: "POST", path: nodeP + "/offline", scope: "platform:admin", body: []field{req("confirm", "confirm", "Exact node name")}},
	{name: "node online", use: "Bring a node back into service", method: "POST", path: nodeP + "/online", scope: "platform:admin"},
	{name: "node remove", use: "Remove a node from the cluster", method: "DELETE", path: nodeP, scope: "platform:admin"},
	{name: "node join-token", use: "Create a one-time join token and command", method: "POST", path: "/nodes/join-tokens", scope: "platform:admin", body: []field{boolean("ingress", "ingress", "Join as an ingress node")},
		before: func(in *invocation) error {
			if in.body["ingress"] == nil {
				in.body["ingress"] = false
			}
			return nil
		}},
	{name: "node panel-endpoints", use: "Addresses agents dial before --panel", method: "GET", path: "/nodes/panel-endpoints", scope: "platform:admin"},
	{name: "node panel-endpoints-set", use: "Replace the panel endpoints (host:port, at most 8)", method: "PUT", path: "/nodes/panel-endpoints", scope: "platform:admin", body: []field{req("endpoints", "endpoints", "Comma-separated host:port list (\"\" clears)")},
		before: func(in *invocation) error {
			if s, ok := in.body["endpoints"].(string); ok {
				in.body["endpoints"] = splitList(s)
			}
			return nil
		}},
	{name: "node panel-backends", use: "Standby panel origins pushed to ingress nodes", method: "GET", path: "/nodes/panel-backends", scope: "platform:admin"},
	{name: "node panel-backends-set", use: "Replace the standby panel origins (at most 8)", method: "PUT", path: "/nodes/panel-backends", scope: "platform:admin", body: []field{req("backends", "backends", "Comma-separated origins (\"\" clears)")},
		before: func(in *invocation) error {
			if s, ok := in.body["backends"].(string); ok {
				in.body["backends"] = splitList(s)
			}
			return nil
		}},

	// ---- platform (admin) ----
	{name: "platform accounts", use: "Registration settings", method: "GET", path: "/platform/accounts/", scope: "platform:admin"},
	{name: "platform accounts-set", use: "Allow or close public registration", method: "PATCH", path: "/platform/accounts/", scope: "platform:admin", body: []field{boolean("allow-registration", "allow_registration", "true or false")},
		before: func(in *invocation) error {
			if !in.set["allow-registration"] {
				return errors.New("--allow-registration or --allow-registration=false is required")
			}
			return nil
		}},
	{name: "platform users", use: "List users", method: "GET", path: "/platform/accounts/users", scope: "platform:admin", query: []qparam{q("search", "search", "Name or email"), q("offset", "offset", "Offset"), q("limit", "limit", "1-100")}},
	{name: "platform reset-password", use: "Create a password reset link for a user", method: "POST", path: "/platform/accounts/users/{user}/reset-password", scope: "platform:admin", body: []field{boolean("send-email", "send_email", "Email the link")},
		before: func(in *invocation) error {
			if in.body["send_email"] == nil {
				in.body["send_email"] = false
			}
			return nil
		}},
	{name: "platform mail", use: "Mail settings", method: "GET", path: "/platform/mail/", scope: "platform:admin"},
	{name: "platform mail-set", use: "Replace mail settings", method: "PUT", path: "/platform/mail/", scope: "platform:admin", dataFile: true,
		body: []field{boolean("enabled", "enabled", "Enable mail"), str("provider", "provider", "resend"), str("from", "from", "Sender"), str("reply-to", "reply_to", "Reply-To"), str("api-key", "api_key", "Provider key (omit to keep, \"\" clears)")}},
	{name: "platform mail-test", use: "Send a test mail to yourself", method: "POST", path: "/platform/mail/test", scope: "platform:admin"},
	{name: "platform github-app", use: "GitHub App status", method: "GET", path: "/platform/github-app/", scope: "platform:admin"},
	{name: "platform github-app-manifest", use: "Start creating a GitHub App from a manifest", method: "POST", path: "/platform/github-app/manifest", scope: "platform:admin",
		body: []field{req("owner", "owner", "user or organization"), str("organization", "organization", "GitHub organization login"), req("name", "name", "App name"), boolean("public", "public", "Public app"), str("org", "org", "Berth org to return to")}},
	{name: "platform github-app-urls", use: "Point the App's webhook at this panel", method: "POST", path: "/platform/github-app/urls", scope: "platform:admin", emptyObject: true, body: []field{boolean("confirm-manual", "confirm_manual", "Record that Setup/Callback URLs were changed on GitHub")}},
	{name: "platform github-app-delete", use: "Forget the stored GitHub App", method: "DELETE", path: "/platform/github-app/", scope: "platform:admin"},
	{name: "platform https", use: "Platform HTTPS: providers (with shared_org_ids) and certificate requests", method: "GET", path: "/platform/https/", scope: "platform:admin"},
	{name: "platform https-records", use: "Platform certificate records", method: "GET", path: "/platform/https/records", scope: "platform:admin"},
	{name: "platform https-provider-set", use: "Add or edit a platform DNS provider, and its organization shares", method: "PUT", path: "/platform/https/providers", scope: "platform:admin", dataFile: true,
		body: []field{str("id", "id", "Provider ID (edit)"), str("name", "name", "Name"), str("kind", "kind", "cloudflare, alidns, tencentcloud, baiducloud, route53, digitalocean or hetzner"),
			str("token", "token", "API token (prefer --token-file)"), file("token-file", "_.token-file", "Read the API token from a file (- for stdin)"),
			str("key-id", "key_id", "Key ID"),
			str("key-secret", "key_secret", "Key secret (prefer --key-secret-file)"), file("key-secret-file", "_.key-secret-file", "Read the key secret from a file (- for stdin)"),
			list("shared-orgs", "shared_org_ids", "Organization IDs this provider is shared with, whole-list replace (comma-separated; omit to keep, empty revokes every share)")},
		before: httpsProviderCredentialFiles},
	{name: "platform https-default-provider", use: "Select the default DNS provider", method: "PUT", path: "/platform/https/default-provider", scope: "platform:admin", body: []field{req("provider", "provider_id", "Provider ID"), boolean("rebind-certificates", "rebind_certificates", "Also move the certificates on the previous default provider")}},
	{name: "platform https-provider-test", use: "Check a provider's credentials", method: "POST", path: "/platform/https/providers/{provider}/test", scope: "platform:admin"},
	{name: "platform https-request", use: "Request platform certificates", method: "POST", path: "/platform/https/certificates", scope: "platform:admin",
		body: []field{req("provider", "provider_id", "Provider ID"), req("names", "names", "Hostnames (comma-separated)")},
		before: func(in *invocation) error {
			if s, ok := in.body["names"].(string); ok {
				in.body["names"] = splitList(s)
			}
			return nil
		}},
	{name: "platform https-retry", use: "Retry a failed platform certificate", method: "POST", path: "/platform/https/certificates/{certificate}/retry", scope: "platform:admin"},
	{name: "platform https-certificate-provider", use: "Change the DNS provider that renews a platform certificate; an issued certificate keeps serving", method: "PUT", path: "/platform/https/certificates/{certificate}/provider", scope: "platform:admin",
		body: []field{req("provider", "provider_id", "Provider ID")}},
	{name: "platform https-provider-delete", use: "Delete a platform DNS provider (409 provider_in_use without --replace-with; 409 provider_shared_in_use while organizations use it)", method: "DELETE", path: "/platform/https/providers/{provider}", scope: "platform:admin",
		query: []qparam{q("replace-with", "replace_with", "Provider ID that takes over this provider's certificates and the default")}},
	{name: "platform https-db-certificate", use: "Turn the automatic *.db.<base domain> wildcard certificate on or off", method: "PUT", path: "/platform/https/db-certificate", scope: "platform:admin",
		body: []field{boolean("enabled", "enabled", "true or false")},
		before: func(in *invocation) error {
			if !in.set["enabled"] {
				return errors.New("--enabled or --enabled=false is required")
			}
			return nil
		}},
	{name: "platform node-cleanup", use: "Node cleanup settings and last results", method: "GET", path: "/platform/node-cleanup/", scope: "platform:admin"},
	{name: "platform node-cleanup-set", use: "Replace node cleanup settings (JSON body)", method: "PUT", path: "/platform/node-cleanup/", scope: "platform:admin", rawBody: true,
		before: func(in *invocation) error {
			if len(in.body) == 0 {
				return errors.New("--data-file is required")
			}
			return nil
		}},
	{name: "platform node-cleanup-run", use: "Start a cleanup run", method: "POST", path: "/platform/node-cleanup/run", scope: "platform:admin"},
	{name: "platform node-cleanup-delete-volume", use: "Delete one orphan volume reported by cleanup", method: "DELETE", path: "/platform/node-cleanup/nodes/{node}/volumes/{volume}", scope: "platform:admin", body: []field{req("confirm", "confirm", "Exact volume name")}},
	{name: "platform orgs", use: "List every organization (id, name, slug, created_at)", method: "GET", path: "/platform/orgs/", scope: "platform:admin"},
	{name: "platform panel-domain", use: "Panel domain state", method: "GET", path: "/platform/panel-domain/", scope: "platform:admin"},
	{name: "platform panel-domain-set", use: "Set the panel domain", method: "PUT", path: "/platform/panel-domain/", scope: "platform:admin",
		body: []field{req("domain", "domain", "Hostname"), boolean("https-only", "https_only", "Redirect HTTP"), boolean("skip-dns-check", "skip_dns_check", "Do not check DNS first")}},
	{name: "platform panel-domain-delete", use: "Remove the panel domain", method: "DELETE", path: "/platform/panel-domain/", scope: "platform:admin"},
	{name: "platform panel-domain-switch", use: "Make https://<domain> the panel URL", method: "POST", path: "/platform/panel-domain/switch", scope: "platform:admin"},
	{name: "platform panel-domain-dns-check", use: "Check a domain's DNS against the ingress nodes", method: "POST", path: "/platform/panel-domain/dns-check", scope: "platform:admin", body: []field{req("domain", "domain", "Hostname")}},

	// ---- updates (admin) ----
	{name: "update status", use: "Update status", method: "GET", path: "/updates/", scope: "platform:admin", aliases: []string{"updates"}},
	{name: "update check", use: "Check for a new release now", method: "POST", path: "/updates/check", scope: "platform:admin"},
	{name: "update settings", use: "Auto-upgrade settings", method: "PATCH", path: "/updates/settings", scope: "platform:admin", dataFile: true,
		body: []field{boolean("auto-upgrade", "auto_upgrade", "Upgrade automatically"), str("window-start", "window_start", "HH:MM UTC"), str("window-end", "window_end", "HH:MM UTC"), boolean("prerelease", "prerelease", "Take prereleases")}},
	{name: "update upgrade", use: "Upgrade the panel to the available version", method: "POST", path: "/updates/upgrade", scope: "platform:admin", body: []field{req("version", "version", "Must equal the status' latest"), boolean("allow-unsigned", "allow_unsigned", "Accept a release without a signature")}},
	{name: "update agents", use: "Roll the agents to the panel's version", method: "POST", path: "/updates/agents", scope: "platform:admin", emptyObject: true, body: []field{list("nodes", "node_ids", "Node IDs (default: every lagging node)")}},
}
