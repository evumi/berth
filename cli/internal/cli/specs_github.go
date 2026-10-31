package cli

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
		body: []field{str("name", "name", "Name"), str("host", "registry", "Registry host"), str("username", "username", "Username"), str("password", "password", "Password or token (prefer --data-file)")}},
	{name: "registry update", use: "Update a credential", method: "PUT", path: orgP + "/registry-credentials/{credential}", scope: "org:admin", dataFile: true,
		body: []field{str("name", "name", "Name"), str("host", "registry", "Registry host"), str("username", "username", "Username"), str("password", "password", "Password or token")}},
	{name: "registry delete", use: "Delete a credential", method: "DELETE", path: orgP + "/registry-credentials/{credential}", scope: "org:admin"},

	// ---- project https ----
	{name: "https status", use: "Project certificate requests and providers", method: "GET", path: projP + "/https", scope: "projects:read"},
	{name: "https provider", use: "Add or edit a DNS provider (owner)", method: "PUT", path: projP + "/https/providers", scope: "org:admin", dataFile: true,
		body: []field{str("id", "id", "Provider ID (edit)"), str("name", "name", "Name"), str("kind", "kind", "cloudflare, alidns or tencentcloud"), str("token", "token", "API token (Cloudflare)"), str("key-id", "key_id", "Key ID"), str("key-secret", "key_secret", "Key secret")}},
	{name: "https provider-test", use: "Read-only check of a provider's credentials", method: "POST", path: projP + "/https/providers/{provider}/test", scope: "org:admin"},
	{name: "https request", use: "Request certificates for names", method: "POST", path: projP + "/https/certificates", scope: "org:admin",
		body: []field{req("provider", "provider_id", "DNS provider ID"), req("names", "names", "Hostnames (comma-separated)")},
		before: func(in *invocation) error {
			if s, ok := in.body["names"].(string); ok {
				in.body["names"] = splitList(s)
			}
			return nil
		}},
	{name: "https retry", use: "Retry a failed certificate request", method: "POST", path: projP + "/https/certificates/{certificate}/retry", scope: "org:admin"},
}
