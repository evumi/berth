package catalog

var githubSpecs = []*spec{
	// ---- github ----
	{name: "github app", use: "GitHub App status of the panel", method: "GET", path: "/github/app", scope: "projects:read"},
	{name: "github connect", use: "URL of the App's install page for this organization", method: "POST", path: orgP + "/github/connect", scope: "projects:write", emptyObject: true, body: []field{str("return-to", "return_to", "Path inside /o/{org}/ to return to")}},
	{name: "github installations", use: "Connected installations", method: "GET", path: orgP + "/github/installations", scope: "projects:read"},
	{name: "github disconnect", use: "Unlink an installation (owner)", method: "DELETE", path: orgP + "/github/installations/{installation}", scope: "org:admin"},
	{name: "github repos", use: "Repositories reachable through the installations", method: "GET", path: orgP + "/github/repos", scope: "projects:read"},

	// ---- registry credentials ----
	{name: "registry list", use: "Pull credentials (metadata)", method: "GET", path: orgP + "/registry-credentials", scope: "org:admin"},
	{name: "registry get", use: "One credential's metadata", method: "GET", path: orgP + "/registry-credentials/{credential}", scope: "org:admin"},
	{name: "registry create", use: "Store a pull credential", method: "POST", path: orgP + "/registry-credentials", scope: "org:admin", dataFile: true,
		body: []field{str("name", "name", "Name"), str("host", "server", "Registry host"), str("username", "username", "Username"), str("password", "password", "Password or token (prefer --data-file)")}},
	{name: "registry update", use: "Update a credential", method: "PUT", path: orgP + "/registry-credentials/{credential}", scope: "org:admin", dataFile: true,
		body: []field{str("name", "name", "Name"), str("host", "server", "Registry host"), str("username", "username", "Username"), str("password", "password", "Password or token")}},
	{name: "registry delete", use: "Delete a credential", method: "DELETE", path: orgP + "/registry-credentials/{credential}", scope: "org:admin"},
	{name: "registry check", use: "Whether an image pulls anonymously and whether the org has a credential for its registry", method: "POST", path: orgP + "/registry/check", scope: "services:read",
		body: []field{str("image", "image", "Image reference, e.g. ghcr.io/acme/app:1")}},

	// ---- organization https (docs/DNS-PROVIDERS-AND-DB-TLS.md §3, §5) ----
	// DNS providers and certificate requests are organization-scoped: one provider is shared
	// by every project. The GET view also lists platform providers shared into this org
	// (source: "platform").
	{name: "https get", use: "Organization HTTPS: DNS providers (own and platform-shared) and certificate requests", method: "GET", path: orgP + "/https/", scope: "projects:read"},
	{name: "https provider-set", use: "Add or edit an organization DNS provider (owner)", method: "PUT", path: orgP + "/https/providers", scope: "org:admin", dataFile: true,
		body: []field{str("id", "id", "Provider ID (edit)"), str("name", "name", "Name"), str("kind", "kind", "cloudflare, alidns, tencentcloud, baiducloud, route53, digitalocean or hetzner"),
			str("token", "token", "API token (Cloudflare/DigitalOcean/Hetzner; prefer --token-file)"), file("token-file", "_.token-file", "Read the API token from a file (- for stdin)"),
			str("key-id", "key_id", "Key ID (AliDNS/DNSPod/Baidu/Route 53)"),
			str("key-secret", "key_secret", "Key secret (AliDNS/DNSPod/Baidu/Route 53; prefer --key-secret-file)"), file("key-secret-file", "_.key-secret-file", "Read the key secret from a file (- for stdin)"),
			num("ttl", "ttl", "Baidu: TXT record TTL seconds (0 = 300)"), num("propagation-timeout", "propagation_timeout", "Baidu: DNS propagation wait seconds (0 = 120)")},
		before: httpsProviderCredentialFiles},
	{name: "https provider-test", use: "Read-only check of a provider's credentials (not for a platform-shared provider)", method: "POST", path: orgP + "/https/providers/{provider}/test", scope: "org:admin"},
	{name: "https request", use: "Request certificates; omit --provider to match by DNS zone (422 no_provider_for_zone / ambiguous_provider)", method: "POST", path: orgP + "/https/certificates", scope: "org:admin",
		body: []field{str("provider", "provider_id", "DNS provider ID (optional; omitted matches by DNS zone)"), req("names", "names", "Hostnames (comma-separated)"), str("project", "project_id", "Tag this request's project (display only)")},
		before: func(in *invocation) error {
			if s, ok := in.body["names"].(string); ok {
				in.body["names"] = splitList(s)
			}
			return nil
		}},
	{name: "https retry", use: "Retry a failed certificate request", method: "POST", path: orgP + "/https/certificates/{certificate}/retry", scope: "org:admin"},
	{name: "https certificate-provider", use: "Change the DNS provider that renews a certificate; an issued certificate keeps serving", method: "PUT", path: orgP + "/https/certificates/{certificate}/provider", scope: "org:admin",
		body: []field{req("provider", "provider_id", "DNS provider ID")}},
	{name: "https provider-delete", use: "Delete an organization DNS provider (409 provider_in_use without --replace-with while certificates use it)", method: "DELETE", path: orgP + "/https/providers/{provider}", scope: "org:admin",
		query: []qparam{q("replace-with", "replace_with", "Provider ID that takes over this provider's certificates")}},

	// ---- deprecated: per-project alias of the organization configuration above ----
	{name: "https project-status", use: "Deprecated: project-filtered view of the organization's HTTPS config; use `https get`", method: "GET", path: projP + "/https", scope: "projects:read"},
	{name: "https project-provider", use: "Deprecated: add or edit a DNS provider via the project route; use `https provider-set`", method: "PUT", path: projP + "/https/providers", scope: "org:admin", dataFile: true,
		body: []field{str("id", "id", "Provider ID (edit)"), str("name", "name", "Name"), str("kind", "kind", "cloudflare, alidns, tencentcloud, baiducloud, route53, digitalocean or hetzner"), str("token", "token", "API token (Cloudflare/DigitalOcean/Hetzner)"), str("key-id", "key_id", "Key ID"), str("key-secret", "key_secret", "Key secret"),
			num("ttl", "ttl", "Baidu: TXT record TTL seconds (0 = 300)"), num("propagation-timeout", "propagation_timeout", "Baidu: DNS propagation wait seconds (0 = 120)")}},
	{name: "https project-provider-test", use: "Deprecated: check a provider's credentials via the project route; use `https provider-test`", method: "POST", path: projP + "/https/providers/{provider}/test", scope: "org:admin"},
	{name: "https project-request", use: "Deprecated: request certificates via the project route; use `https request`", method: "POST", path: projP + "/https/certificates", scope: "org:admin",
		body: []field{req("provider", "provider_id", "DNS provider ID"), req("names", "names", "Hostnames (comma-separated)")},
		before: func(in *invocation) error {
			if s, ok := in.body["names"].(string); ok {
				in.body["names"] = splitList(s)
			}
			return nil
		}},
	{name: "https project-retry", use: "Deprecated: retry a failed certificate request via the project route; use `https retry`", method: "POST", path: projP + "/https/certificates/{certificate}/retry", scope: "org:admin"},
}

// httpsProviderCredentialFiles merges --token-file/--key-secret-file into the token/key_secret
// body fields, so a DNS provider credential need not appear on the command line or in shell
// history (the data-file --token/--key-secret flags remain for scripts that already redact).
var httpsProviderCredentialFiles = fromFiles(fileFlag{"token-file", "token", "token"}, fileFlag{"key-secret-file", "key-secret", "key_secret"})
