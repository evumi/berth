package api

import (
	"slices"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/cli/catalog"
	"github.com/evumi/berth/internal/panel/oauth"
)

// TestCatalogMatchesBearerScopes keeps the CLI's command table (which MCP tools also serve)
// in step with the router: every command resolves to a route that bearer tokens may use,
// under the same scope, and the catalog's high-risk mirror equals oauth.Catalog.
func TestCatalogMatchesBearerScopes(t *testing.T) {
	h := newHarness(t)
	mux := h.s.routes().(*chi.Mux)
	if len(catalog.All()) < 200 {
		t.Fatalf("catalog has %d commands", len(catalog.All()))
	}
	fill := strings.NewReplacer("{", "x", "}", "")
	reached := map[string]bool{}
	for _, c := range catalog.All() {
		path := apiPrefix + fill.Replace(c.Path)
		pattern := mux.Find(chi.NewRouteContext(), c.Method, path)
		if pattern == "" {
			t.Errorf("%s: %s %s is not a route", c.Name, c.Method, c.Path)
			continue
		}
		key := c.Method + " " + strings.TrimPrefix(pattern, apiPrefix)
		reached[key] = true
		scope, ok := bearerScopes[key]
		switch {
		case !ok:
			t.Errorf("%s: %s is session-only; CLI and MCP tokens cannot call it", c.Name, key)
		case scope != c.Scope:
			t.Errorf("%s: catalog says scope %q, bearerScopes says %q for %s", c.Name, c.Scope, scope, key)
		}
	}
	// The other direction: a route tokens may call has a command, so CLI users and MCP
	// clients reach it too, unless it is listed here with the reason it has none.
	for key := range bearerScopes {
		if !reached[key] && !withoutCommand[key] {
			t.Errorf("%s: bearer tokens may call it but no catalog command does (add a spec in cli/catalog or list it in withoutCommand)", key)
		}
	}
	for key := range withoutCommand {
		if reached[key] {
			t.Errorf("%s: listed in withoutCommand but a catalog command reaches it", key)
		}
		if _, ok := bearerScopes[key]; !ok {
			t.Errorf("%s: listed in withoutCommand but not in bearerScopes", key)
		}
	}
	var want []string
	for _, s := range oauth.Catalog {
		if s.HighRisk {
			want = append(want, s.Name)
		}
	}
	slices.Sort(want)
	if got := catalog.HighRiskScopes(); !slices.Equal(got, want) {
		t.Errorf("catalog high-risk scopes %v, oauth.Catalog %v", got, want)
	}
	// berth login asks for exactly what the one-click consent grants: the defaults.
	login := []string{"openid", "offline_access"}
	for _, s := range oauth.Catalog {
		if s.Default {
			login = append(login, s.Name)
		}
	}
	if got := catalog.LoginScopes(); !slices.Equal(got, login) {
		t.Errorf("catalog.LoginScopes() %v, want openid, offline_access and the oauth.Catalog defaults %v", got, login)
	}
}

// withoutCommand are bearer routes deliberately left out of the CLI command table.
var withoutCommand = map[string]bool{
	// Raw chunked upload of a dump; terminals stage imports from a URL (database import-url).
	"PUT /orgs/{org}/services/{service}/imports/{import}/content": true,
	// Multipart release artifact upload compatible with sentry-cli / webpack plugins (CLI uses `otel sourcemap-upload`).
	"POST /orgs/{org}/services/{service}/sentry-compat/releases/{release}/files":  true,
	"POST /orgs/{org}/services/{service}/sentry-compat/releases/{release}/files/": true,
	// Path redirect rules (managed via web UI or `berth api`).
	"GET /orgs/{org}/services/{service}/redirects":               true,
	"POST /orgs/{org}/services/{service}/redirects":              true,
	"DELETE /orgs/{org}/services/{service}/redirects/{redirect}": true,
	// Streaming tarball upload for `berth deploy --dir`.
	"POST /orgs/{org}/services/{service}/static-upload": true,
	// Static bundle storage backend settings (managed via web UI or `berth api`).
	"GET /orgs/{org}/static-storage":    true,
	"PUT /orgs/{org}/static-storage":    true,
	"DELETE /orgs/{org}/static-storage": true,
	"GET /platform/static-storage/":     true,
	"PUT /platform/static-storage/":     true,
	// Single-VM demo mode settings and manual cleanup (managed via web UI or `berth api`).
	"GET /platform/demo/":         true,
	"PUT /platform/demo/":         true,
	"POST /platform/demo/init":    true,
	"POST /platform/demo/cleanup": true,
	// Tiered telemetry retention, WAF 3-year daily trend, and cold Parquet archive export (managed via web UI, `berth api`, or `berth-panel archive`).
	// The mesh's Headscale is managed on the nodes and updates pages (no command yet).
	"GET /platform/mesh/":                          true,
	"POST /platform/mesh/adopt":                    true,
	"POST /platform/mesh/api-key/rotate":           true,
	"PUT /platform/mesh/certificate":               true,
	"POST /platform/mesh/check":                    true,
	"POST /platform/mesh/release":                  true,
	"POST /platform/mesh/restart":                  true,
	"POST /platform/mesh/rollback":                 true,
	"POST /platform/mesh/setup":                    true,
	"POST /platform/mesh/setup/cancel":             true,
	"POST /platform/mesh/upgrade":                  true,
	"GET /platform/telemetry/":                     true,
	"PUT /platform/telemetry/":                     true,
	"POST /platform/telemetry/duckdb/install":      true,
	"GET /orgs/{org}/projects/{project}/waf/trend": true,
	// Browser check counts (the settings page, or `berth api`).
	"GET /orgs/{org}/projects/{project}/waf/browser-check": true,
	"GET /orgs/{org}/telemetry/archives":                   true,
	"POST /orgs/{org}/telemetry/archives/export":           true,
	"POST /orgs/{org}/telemetry/query":                     true,
	"POST /orgs/{org}/telemetry/compact":                   true,
	// Compatibility twin of /resume; `preview wake` is an alias of `preview resume`.
	"POST /orgs/{org}/environments/{env}/wake": true,
	// Public status page management is driven from the Uptime UI and REST API.
	"GET /orgs/{org}/status-pages":                                      true,
	"POST /orgs/{org}/status-pages":                                     true,
	"GET /orgs/{org}/status-pages/{page}":                               true,
	"PATCH /orgs/{org}/status-pages/{page}":                             true,
	"DELETE /orgs/{org}/status-pages/{page}":                            true,
	"PUT /orgs/{org}/status-pages/{page}/items":                         true,
	"POST /orgs/{org}/status-pages/{page}/incidents":                    true,
	"PATCH /orgs/{org}/status-pages/{page}/incidents/{incident}":        true,
	"DELETE /orgs/{org}/status-pages/{page}/incidents/{incident}":       true,
	"POST /orgs/{org}/status-pages/{page}/incidents/{incident}/updates": true,
	// The database creation form checks storage before a service exists; also available through `berth api`.
	"GET /orgs/{org}/projects/{project}/backup-settings": true,
	// One-time decrypted backup download stream; CLI prepares downloads via `service backup-download`.
	"GET /orgs/{org}/services/{service}/backups/{backup}/download/{token}": true,
	// WebSocket streaming sandbox exec console (CLI/MCP uses synchronous POST .../exec).
	"GET /orgs/{org}/sandboxes/{sandbox}/exec/ws": true,
	// Raw CSV/NDJSON streaming usage export (CLI uses `sandbox usage` or `berth api`).
	"GET /orgs/{org}/sandboxes/usage/export": true,
	// Raw binary streaming file fallback (CLI uses `sandbox read-file` / `write-file`; large streams use direct data_url).
	"GET /orgs/{org}/sandboxes/{sandbox}/files/stream": true,
	"PUT /orgs/{org}/sandboxes/{sandbox}/files/stream": true,
	// Programmatic process inspection/stdin/signaling and stateful code-interpreter context lifecycle (driven via SDKs / data plane).
	"GET /orgs/{org}/sandboxes/{sandbox}/processes/{proc}":                 true,
	"POST /orgs/{org}/sandboxes/{sandbox}/processes/{proc}/input":          true,
	"POST /orgs/{org}/sandboxes/{sandbox}/processes/{proc}/signal":         true,
	"POST /orgs/{org}/sandboxes/{sandbox}/code/contexts":                   true,
	"GET /orgs/{org}/sandboxes/{sandbox}/code/contexts":                    true,
	"DELETE /orgs/{org}/sandboxes/{sandbox}/code/contexts/{context}":       true,
	"POST /orgs/{org}/sandboxes/{sandbox}/code/contexts/{context}/restart": true,
	// Project-scoped mirrors of org-level sandbox routes for project-scoped machine tokens and SDKs.
	"GET /orgs/{org}/projects/{project}/sandboxes/templates":                                  true,
	"GET /orgs/{org}/projects/{project}/sandboxes/usage":                                      true,
	"GET /orgs/{org}/projects/{project}/sandboxes/usage/export":                               true,
	"GET /orgs/{org}/projects/{project}/sandboxes":                                            true,
	"POST /orgs/{org}/projects/{project}/sandboxes":                                           true,
	"GET /orgs/{org}/projects/{project}/sandboxes/{sandbox}":                                  true,
	"GET /orgs/{org}/projects/{project}/sandboxes/{sandbox}/stats":                            true,
	"POST /orgs/{org}/projects/{project}/sandboxes/{sandbox}/publish-static":                  true,
	"POST /orgs/{org}/projects/{project}/sandboxes/{sandbox}/exec":                            true,
	"GET /orgs/{org}/projects/{project}/sandboxes/{sandbox}/exec/ws":                          true,
	"GET /orgs/{org}/projects/{project}/sandboxes/{sandbox}/terminal":                         true,
	"GET /orgs/{org}/projects/{project}/sandboxes/{sandbox}/files":                            true,
	"PUT /orgs/{org}/projects/{project}/sandboxes/{sandbox}/files":                            true,
	"DELETE /orgs/{org}/projects/{project}/sandboxes/{sandbox}/files":                         true,
	"GET /orgs/{org}/projects/{project}/sandboxes/{sandbox}/files/stream":                     true,
	"PUT /orgs/{org}/projects/{project}/sandboxes/{sandbox}/files/stream":                     true,
	"PATCH /orgs/{org}/projects/{project}/sandboxes/{sandbox}":                                true,
	"PATCH /orgs/{org}/projects/{project}/sandboxes/{sandbox}/timeout":                        true,
	"POST /orgs/{org}/projects/{project}/sandboxes/{sandbox}/stop":                            true,
	"POST /orgs/{org}/projects/{project}/sandboxes/{sandbox}/start":                           true,
	"POST /orgs/{org}/projects/{project}/sandboxes/{sandbox}/pause":                           true,
	"POST /orgs/{org}/projects/{project}/sandboxes/{sandbox}/resume":                          true,
	"POST /orgs/{org}/projects/{project}/sandboxes/{sandbox}/revert":                          true,
	"POST /orgs/{org}/projects/{project}/sandboxes/{sandbox}/fork":                            true,
	"POST /orgs/{org}/projects/{project}/sandboxes/{sandbox}/kill":                            true,
	"DELETE /orgs/{org}/projects/{project}/sandboxes/{sandbox}":                               true,
	"POST /orgs/{org}/projects/{project}/sandboxes/{sandbox}/tokens":                          true,
	"POST /orgs/{org}/projects/{project}/sandboxes/{sandbox}/tokens/revoke":                   true,
	"POST /orgs/{org}/projects/{project}/sandboxes/{sandbox}/processes":                       true,
	"GET /orgs/{org}/projects/{project}/sandboxes/{sandbox}/processes":                        true,
	"GET /orgs/{org}/projects/{project}/sandboxes/{sandbox}/processes/{proc}":                 true,
	"GET /orgs/{org}/projects/{project}/sandboxes/{sandbox}/processes/{proc}/logs":            true,
	"POST /orgs/{org}/projects/{project}/sandboxes/{sandbox}/processes/{proc}/input":          true,
	"POST /orgs/{org}/projects/{project}/sandboxes/{sandbox}/processes/{proc}/signal":         true,
	"DELETE /orgs/{org}/projects/{project}/sandboxes/{sandbox}/processes/{proc}":              true,
	"POST /orgs/{org}/projects/{project}/sandboxes/{sandbox}/code/contexts":                   true,
	"GET /orgs/{org}/projects/{project}/sandboxes/{sandbox}/code/contexts":                    true,
	"DELETE /orgs/{org}/projects/{project}/sandboxes/{sandbox}/code/contexts/{context}":       true,
	"POST /orgs/{org}/projects/{project}/sandboxes/{sandbox}/code/contexts/{context}/restart": true,
	"POST /orgs/{org}/projects/{project}/sandboxes/{sandbox}/code/run":                        true,
	// Feature flags (project & platform rollouts; managed via web UI, SDKs, or `berth api`).
	"GET /platform/feature-flags/":                                                   true,
	"POST /platform/feature-flags/":                                                  true,
	"GET /platform/feature-flags/{key}":                                              true,
	"PUT /platform/feature-flags/{key}":                                              true,
	"DELETE /platform/feature-flags/{key}":                                           true,
	"PUT /platform/feature-flags/{key}/internal-access":                              true,
	"GET /platform/feature-flags/{key}/orgs":                                         true,
	"POST /platform/feature-flags/{key}/evaluate":                                    true,
	"GET /platform/orgs/{org}/feature-flags":                                         true,
	"PUT /platform/orgs/{org}/feature-flags":                                         true,
	"GET /orgs/{org}/feature-flags":                                                  true,
	"GET /orgs/{org}/projects/{project}/environments/{env}/flags":                    true,
	"PUT /orgs/{org}/projects/{project}/environments/{env}/flags":                    true,
	"POST /orgs/{org}/projects/{project}/environments/{env}/flags":                   true,
	"PUT /orgs/{org}/projects/{project}/environments/{env}/flags/{key}":              true,
	"DELETE /orgs/{org}/projects/{project}/environments/{env}/flags/{key}":           true,
	"POST /orgs/{org}/projects/{project}/environments/{env}/flags/{key}/rotate-salt": true,
	"POST /orgs/{org}/projects/{project}/environments/{env}/flags/evaluate":          true,
	"GET /orgs/{org}/projects/{project}/environments/{env}/flags/versions":           true,
	"GET /orgs/{org}/projects/{project}/environments/{env}/flags/versions/{version}": true,
	"POST /orgs/{org}/projects/{project}/environments/{env}/flags/rollback":          true,
}
