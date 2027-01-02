package catalog

var platformSpecs = []*spec{
	// ---- nodes (platform admin) ----
	{name: "node list", use: "List nodes", method: "GET", path: "/nodes/", scope: "platform:admin", aliases: []string{"nodes"}},
	{name: "node resources", use: "Cluster planning totals and per-node resources", method: "GET", path: "/nodes/resources", scope: "platform:admin"},
	{name: "node metrics", use: "Node memory, one point per minute", method: "GET", path: nodeP + "/metrics", scope: "platform:admin", query: []qparam{q("since", "since", "RFC 3339 start (default 1 h ago)")}},
	{name: "node update", use: "Region, scheduling flags, runner roles, cost tier and public address", method: "PATCH", path: nodeP, scope: "platform:admin",
		body:   []field{str("region", "region", "Region label such as hk or us-west (\"\" clears)"), str("public-address", "public_address", "IP or DNS name (\"\" clears)"), boolean("worker", "worker", "Runs instances"), boolean("builder", "builder", "Preferred for builds"), boolean("cordoned", "cordoned", "No new work"), boolean("database-ingress", "database_ingress", "Authorize the node to host database external ingress listeners"), boolean("runner", "runner", "Eligible for ephemeral GitHub Actions runners"), boolean("dedicated-ci", "dedicated_ci", "Dedicated CI-only host (requires worker=false and ingress=false)"), num("cost-tier", "cost_tier", "Cost-first scheduling priority (0 = free/static preferred)")},
		before: needsBody("one of --region, --public-address, --worker, --builder, --cordoned, --database-ingress, --runner, --dedicated-ci or --cost-tier is required")},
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

	{name: "node ingress", use: "Ingress promotion progress, backend checks and DNS summary of a node", method: "GET", path: nodeP + "/ingress", scope: "platform:admin"},
	{name: "node ingress-promote", use: "Start (or retry) making a node an ingress node", method: "POST", path: nodeP + "/ingress", scope: "platform:admin"},
	{name: "node ingress-dns-check", use: "Check where the node's hostnames point (writes no records)", method: "POST", path: nodeP + "/ingress/dns-check", scope: "platform:admin"},
	{name: "node ingress-recheck", use: "Verify every hostname's backends from the node again", method: "POST", path: nodeP + "/ingress/recheck", scope: "platform:admin"},
	{name: "node ingress-migrate", use: "Move loopback-published backends of the node's hostnames onto the mesh (--confirm restarts stateful services)", method: "POST", path: nodeP + "/ingress/migrate", scope: "platform:admin",
		body: []field{boolean("confirm", "confirm", "Also restart stateful services once")}},
	{name: "node edge-logs", use: "Edge runtime log of an ingress node, newest page first", method: "GET", path: nodeP + "/edge-logs", scope: "platform:admin",
		query: []qparam{q("before", "before", "The previous page's next"), q("level", "level", "DEBUG, INFO, WARN or ERROR (default all)")}},
	{name: "node panel-move", use: "State of a panel move to another node", method: "GET", path: "/nodes/panel-move", scope: "platform:admin"},
	{name: "node panel-move-start", use: "Prepare moving the panel to a node", method: "POST", path: "/nodes/panel-move", scope: "platform:admin",
		body: []field{req("to", "node_id", "Destination node ID")}},
	{name: "node panel-move-switch", use: "Retire this panel in favor of the prepared node", method: "POST", path: "/nodes/panel-move/switch", scope: "platform:admin",
		body: []field{req("confirm", "confirm", "Exact destination node name"), boolean("force", "force", "Switch despite blockers")}},
	{name: "node panel-move-cancel", use: "Cancel a panel move before the switch", method: "POST", path: "/nodes/panel-move/cancel", scope: "platform:admin"},
	{name: "node panel-move-complete", use: "Finish a panel move on the promoted panel", method: "POST", path: "/nodes/panel-move/complete", scope: "platform:admin"},

	// ---- platform (admin) ----
	{name: "platform accounts", use: "Registration settings", method: "GET", path: "/platform/accounts/", scope: "platform:admin"},
	{name: "platform accounts-set", use: "Allow or close public registration", method: "PATCH", path: "/platform/accounts/", scope: "platform:admin", body: []field{boolean("allow-registration", "allow_registration", "true or false")},
		before: needsBool("allow-registration")},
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
		body: []field{req("owner", "owner", "user or organization"), str("organization", "organization", "GitHub organization login"), req("name", "name", "App name"), boolean("public", "public", "Public app"), str("org", "org", "Berth org to return to"), boolean("enable-runners", "enable_runners", "Include administration:write and workflow_job for Berth GitHub Actions runners")}},
	{name: "platform github-app-urls", use: "Point the App's webhook at this panel", method: "POST", path: "/platform/github-app/urls", scope: "platform:admin", emptyObject: true, body: []field{boolean("confirm-manual", "confirm_manual", "Record that Setup/Callback URLs were changed on GitHub")}},
	{name: "platform git-trusted-hosts", use: "Private-address Git hosts organizations may connect (host or host:port)", method: "GET", path: "/platform/git-trusted-hosts", scope: "platform:admin"},
	{name: "platform git-trusted-hosts-set", use: "Replace the trusted Git hosts (lowercase host or host:port, at most 100; --hosts \"\" clears the list)", method: "PUT", path: "/platform/git-trusted-hosts", scope: "platform:admin",
		body: []field{{flag: "hosts", key: "hosts", usage: "Comma-separated hosts", kind: KindList, required: true}}},
	{name: "platform github-app-delete", use: "Forget the stored GitHub App", method: "DELETE", path: "/platform/github-app/", scope: "platform:admin"},
	{name: "platform https", use: "Platform HTTPS: providers (with shared_org_ids) and certificate requests", method: "GET", path: "/platform/https/", scope: "platform:admin"},
	{name: "platform https-records", use: "Platform certificate records", method: "GET", path: "/platform/https/records", scope: "platform:admin"},
	{name: "platform https-provider-set", use: "Add or edit a platform DNS provider, and its organization shares", method: "PUT", path: "/platform/https/providers", scope: "platform:admin", dataFile: true,
		body: []field{str("id", "id", "Provider ID (edit)"), str("name", "name", "Name"), str("kind", "kind", "cloudflare, alidns, tencentcloud, baiducloud, route53, digitalocean or hetzner"),
			str("token", "token", "API token (prefer --token-file)"), file("token-file", "_.token-file", "Read the API token from a file (- for stdin)"),
			str("key-id", "key_id", "Key ID"),
			str("key-secret", "key_secret", "Key secret (prefer --key-secret-file)"), file("key-secret-file", "_.key-secret-file", "Read the key secret from a file (- for stdin)"),
			num("ttl", "ttl", "Baidu: TXT record TTL seconds (0 = 300)"), num("propagation-timeout", "propagation_timeout", "Baidu: DNS propagation wait seconds (0 = 120)"),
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
		body:   []field{boolean("enabled", "enabled", "true or false")},
		before: needsBool("enabled")},
	{name: "platform node-cleanup", use: "Node cleanup settings and last results", method: "GET", path: "/platform/node-cleanup/", scope: "platform:admin"},
	{name: "platform node-cleanup-set", use: "Replace node cleanup settings (JSON body)", method: "PUT", path: "/platform/node-cleanup/", scope: "platform:admin", rawBody: true,
		before: needsBody("--data-file is required")},
	{name: "platform node-cleanup-run", use: "Start a cleanup run", method: "POST", path: "/platform/node-cleanup/run", scope: "platform:admin"},
	{name: "platform node-cleanup-delete-volume", use: "Delete one orphan volume reported by cleanup", method: "DELETE", path: "/platform/node-cleanup/nodes/{node}/volumes/{volume}", scope: "platform:admin", body: []field{req("confirm", "confirm", "Exact volume name")}},
	{name: "platform orgs", use: "List every organization (id, name, slug, created_at)", method: "GET", path: "/platform/orgs/", scope: "platform:admin"},
	{name: "platform demo-sandbox-exemption", use: "Show whether demo mode's sandbox limits are lifted for an organization", method: "GET", path: "/platform/orgs/{org}/demo-sandbox-exemption", scope: "platform:admin"},
	{name: "platform demo-sandbox-exemption-set", use: "Lift or restore demo mode's sandbox limits for an organization", method: "PUT", path: "/platform/orgs/{org}/demo-sandbox-exemption", scope: "platform:admin",
		body: []field{boolean("exempt", "exempt", "true or false")}, before: needsBool("exempt")},
	{name: "platform panel-domain", use: "Panel domain state", method: "GET", path: "/platform/panel-domain/", scope: "platform:admin"},
	{name: "platform panel-domain-set", use: "Set the panel domain", method: "PUT", path: "/platform/panel-domain/", scope: "platform:admin",
		body: []field{req("domain", "domain", "Hostname"), boolean("https-only", "https_only", "Redirect HTTP"), boolean("skip-dns-check", "skip_dns_check", "Do not check DNS first")}},
	{name: "platform panel-domain-delete", use: "Remove the panel domain", method: "DELETE", path: "/platform/panel-domain/", scope: "platform:admin"},
	{name: "platform panel-domain-switch", use: "Make https://<domain> the panel URL", method: "POST", path: "/platform/panel-domain/switch", scope: "platform:admin"},
	{name: "platform panel-domain-dns-check", use: "Check a domain's DNS against the ingress nodes", method: "POST", path: "/platform/panel-domain/dns-check", scope: "platform:admin", body: []field{req("domain", "domain", "Hostname")}},
	{name: "platform public-ports", use: "Platform custom public port allowlist and default UDP rate limit", method: "GET", path: "/platform/public-ports/", scope: "platform:admin"},
	{name: "platform public-ports-set", use: "Update platform custom allowed public ports/ranges and default UDP rate limit", method: "PUT", path: "/platform/public-ports/", scope: "platform:admin", dataFile: true,
		body: []field{
			str("allowed-custom-ports", "allowed_custom_public_ports", "Comma-separated custom ports/ranges outside 20000-29999 (e.g. 1883,25565,19132)"),
			num("udp-rate-limit-pps", "default_udp_rate_limit_pps", "Default per-IP UDP packet rate limit (0 disables)"),
		}},
	{name: "platform waf", use: "Platform WAF settings, node status and counters", method: "GET", path: "/platform/waf/", scope: "platform:admin"},
	{name: "platform waf-set", use: "Replace platform WAF settings (JSON body; omitted fields take their defaults)", method: "PUT", path: "/platform/waf/", scope: "platform:admin", dataFile: true,
		before: needsBody("--data-file is required")},
	{name: "platform waf-events", use: "Matching WAF events of every organization, newest first", method: "GET", path: "/platform/waf/events", scope: "platform:admin",
		query: []qparam{q("action", "action", "log or block"), q("org", "org", "Only this organization ID"), q("request-id", "request_id", "Request ID"), q("before", "before", "The previous page's next"), q("limit", "limit", "1-200 (default 50)")}},
	{name: "platform waf-reinstall", use: "Retry the verified WAF installation on the nodes", method: "POST", path: "/platform/waf/reinstall", scope: "platform:admin"},
	{name: "platform waf-ip-blocks", use: "IP addresses blocked on every domain", method: "GET", path: "/platform/waf/ip-blocks", scope: "platform:admin",
		query: []qparam{q("active", "active", "1: only those in force"), q("before", "before", "The previous page's next_before"), q("limit", "limit", "1-200 (default 50)")}},
	{name: "platform waf-ip-block", use: "Block an IP address on every domain of every organization", method: "POST", path: "/platform/waf/ip-blocks", scope: "platform:admin",
		body: []field{req("address", "address", "IP address, or a range in CIDR notation"), num("minutes", "duration_minutes", "How long, in minutes (default 60)"), boolean("permanent", "permanent", "No end (owners only)"),
			str("reason", "reason", "Why, for your colleagues"), boolean("confirm", "confirm", "Go ahead after reading the warnings of an earlier answer")}},
	{name: "platform waf-ip-unblock", use: "Lift a platform IP block", method: "DELETE", path: "/platform/waf/ip-blocks/{block}", scope: "platform:admin"},
	{name: "platform moe", use: "JavaScript extension runtime settings and ingress status", method: "GET", path: "/platform/moe/", scope: "platform:admin"},
	{name: "platform moe-set", use: "Replace JavaScript extension runtime settings", method: "PUT", path: "/platform/moe/", scope: "platform:admin",
		body: []field{boolean("enabled", "enabled", "Run extensions"), {flag: "cpu", key: "cpu", usage: "CPU limit, 1-8", kind: KindInt, required: true},
			{flag: "memory-mb", key: "memory_mb", usage: "Memory limit (MiB), 64-1024", kind: KindInt, required: true}},
		before: needsBool("enabled")},
	{name: "platform geo", use: "Geographic routing settings and state", method: "GET", path: "/platform/geo/", scope: "platform:admin"},
	{name: "platform geo-set", use: "Replace geographic routing settings (fields left out are cleared: start from platform geo)", method: "PUT", path: "/platform/geo/", scope: "platform:admin", dataFile: true,
		body: []field{{flag: "enabled", key: "enabled", usage: "Route by country", kind: KindBool, required: true},
			str("default-node", "default_node", "Default ingress node (omitted or \"\": picked automatically)"),
			{flag: "rules", key: "rules", usage: "JSON list [{country, regions}], the whole list ([] clears)", kind: KindJSON, required: true},
			boolean("city", "city", "Send city-level location headers (nodes load db-ip City Lite, about 130 MB; default false)")}},
	{name: "platform otel", use: "OpenTelemetry plugin settings, node status and per-org storage", method: "GET", path: "/plugins/otel", scope: "platform:admin"},
	{name: "platform otel-set", use: "Replace OpenTelemetry plugin settings", method: "PUT", path: "/plugins/otel", scope: "platform:admin", dataFile: true,
		body: []field{{flag: "enabled", key: "enabled", usage: "Run the OTel plugin on worker nodes", kind: KindBool, required: true},
			num("cpu-limit", "cpu_limit", "CPU limit per node (cores)"),
			num("memory-limit-mb", "memory_limit_mb", "Memory limit per node (MiB)"),
			num("retention-days", "retention_days", "Default retention per organization, 1-90 days"),
			num("max-storage-mb-per-org", "max_storage_mb_per_org", "Default storage cap per organization, 32-102400 MB"),
			num("grpc-port", "grpc_port", "Optional node bridge OTLP/gRPC port (0 = disabled)")}},
	{name: "platform edge-cache", use: "Edge cache settings and per-node counters", method: "GET", path: "/platform/edge-cache/", scope: "platform:admin"},
	{name: "platform edge-cache-set", use: "Replace edge cache settings (omitted fields take their defaults)", method: "PUT", path: "/platform/edge-cache/", scope: "platform:admin",
		body: []field{boolean("enabled", "enabled", "Cache responses (default true)"), num("memory-mb", "memory_mb", "Memory tier per node (default 256)"),
			num("disk-mb", "disk_mb", "Disk tier per node, 0 = none (default 2048)"), num("max-object-mb", "max_object_mb", "Largest cached object (default 8)")},
		before: needsBody("one of --enabled, --memory-mb, --disk-mb or --max-object-mb is required")},
	{name: "platform edge-overview", use: "Ingress nodes with their edge, cache, WAF and geo state", method: "GET", path: "/platform/edge/overview", scope: "platform:admin"},
	{name: "platform storage", use: "Per-node disk use, per-service usage and log limits", method: "GET", path: "/platform/storage/", scope: "platform:admin",
		query: []qparam{q("fresh", "fresh", "1 measures again (waits up to 15 s)")}},
	{name: "platform storage-cleanup-preview", use: "What a cleanup would free; changes nothing", method: "POST", path: "/platform/storage/cleanup/preview", scope: "platform:admin", emptyObject: true,
		body: storageCleanupFields},
	{name: "platform storage-cleanup", use: "Free images, build cache, logs or temporary directories", method: "POST", path: "/platform/storage/cleanup", scope: "platform:admin", emptyObject: true,
		body: storageCleanupFields},
	{name: "platform storage-volume-preview", use: "Check that a volume is still an orphan", method: "POST", path: "/platform/storage/nodes/{node}/volumes/{volume}/preview", scope: "platform:admin", emptyObject: true},
	{name: "platform storage-volume-delete", use: "Delete one orphan service volume", method: "DELETE", path: "/platform/storage/nodes/{node}/volumes/{volume}", scope: "platform:admin", body: []field{req("confirm", "confirm", "Exact volume name")}},

	// ---- updates (admin) ----
	{name: "update status", use: "Update status", method: "GET", path: "/updates/", scope: "platform:admin", aliases: []string{"updates"}},
	{name: "update check", use: "Check for a new release now", method: "POST", path: "/updates/check", scope: "platform:admin"},
	{name: "update settings", use: "Auto-upgrade settings", method: "PATCH", path: "/updates/settings", scope: "platform:admin", dataFile: true,
		body: []field{boolean("auto-upgrade", "auto_upgrade", "Upgrade automatically"), str("window-start", "window_start", "HH:MM UTC"), str("window-end", "window_end", "HH:MM UTC"), boolean("prerelease", "prerelease", "Take prereleases")}},
	{name: "update upgrade", use: "Upgrade the panel to the available version", method: "POST", path: "/updates/upgrade", scope: "platform:admin", body: []field{req("version", "version", "Must equal the status' latest"), boolean("allow-unsigned", "allow_unsigned", "Accept a release without a signature")}},
	{name: "update agents", use: "Roll the agents to the panel's version", method: "POST", path: "/updates/agents", scope: "platform:admin", emptyObject: true, body: []field{list("nodes", "node_ids", "Node IDs (default: every lagging node)")}},
}

var storageCleanupFields = []field{str("node", "node_id", "Node ID (default every node)"), boolean("images", "images", "Unused images"),
	boolean("build-cache", "build_cache", "Build cache"), boolean("logs", "logs", "Rotated logs"), boolean("temp-dirs", "temp_dirs", "Temporary directories"),
	str("org-id", "org_id", "Only this organization's"), str("service-id", "service_id", "Only this service's")}
