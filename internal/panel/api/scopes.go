package api

import (
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/panel/auth"
	"github.com/evumi/berth/internal/panel/oauth"
)

// bearerScopes is the scope an OAuth access token needs for each route, keyed by method and
// chi pattern under /api/v1. It is the only way a bearer token reaches a handler: a route
// that is not listed (sign-in, setup, the consent API, GitHub callbacks, creating orgs)
// needs a browser session. The role checks still run, so a grant never exceeds its user.
// TestBearerScopeTable keeps this in step with the router.
var bearerScopes = map[string]string{
	"GET /orgs/{org}/services/{service}/external-access/ca.pem": oauth.ScopeServicesRead,
	"GET /github/app":                                                                   oauth.ScopeProjectsRead,
	"GET /me":                                                                           oauth.ScopeAccountRead,
	"GET /nodes/":                                                                       oauth.ScopePlatformAdmin,
	"POST /nodes/join-tokens":                                                           oauth.ScopePlatformAdmin,
	"GET /nodes/panel-endpoints":                                                        oauth.ScopePlatformAdmin,
	"PUT /nodes/panel-endpoints":                                                        oauth.ScopePlatformAdmin,
	"GET /nodes/panel-backends":                                                         oauth.ScopePlatformAdmin,
	"PUT /nodes/panel-backends":                                                         oauth.ScopePlatformAdmin,
	"GET /nodes/resources":                                                              oauth.ScopePlatformAdmin,
	"DELETE /nodes/{node}":                                                              oauth.ScopePlatformAdmin,
	"PATCH /nodes/{node}":                                                               oauth.ScopePlatformAdmin,
	"POST /nodes/{node}/drain":                                                          oauth.ScopePlatformAdmin,
	"POST /nodes/{node}/offline":                                                        oauth.ScopePlatformAdmin,
	"POST /nodes/{node}/online":                                                         oauth.ScopePlatformAdmin,
	"GET /nodes/{node}/metrics":                                                         oauth.ScopePlatformAdmin,
	"GET /orgs/{org}/":                                                                  oauth.ScopeOrgRead,
	"PATCH /orgs/{org}/":                                                                oauth.ScopeOrgAdmin,
	"GET /orgs/{org}/audit":                                                             oauth.ScopeOrgAdmin,
	"DELETE /orgs/{org}/backup-target":                                                  oauth.ScopeOrgAdmin,
	"GET /orgs/{org}/backup-target":                                                     oauth.ScopeOrgRead,
	"PUT /orgs/{org}/backup-target":                                                     oauth.ScopeOrgAdmin,
	"GET /orgs/{org}/deployments/{deployment}":                                          oauth.ScopeServicesRead,
	"GET /orgs/{org}/deployments/{deployment}/build-log":                                oauth.ScopeLogsRead,
	"POST /orgs/{org}/deployments/{deployment}/cancel":                                  oauth.ScopeDeploy,
	"POST /orgs/{org}/deployments/{deployment}/rollback":                                oauth.ScopeDeploy,
	"GET /orgs/{org}/deployments/{deployment}/stream":                                   oauth.ScopeLogsRead,
	"DELETE /orgs/{org}/domains/{domain}":                                               oauth.ScopeServicesWrite,
	"POST /orgs/{org}/environments/{env}/approve":                                       oauth.ScopeDeploy,
	"POST /orgs/{org}/environments/{env}/resume":                                        oauth.ScopeDeploy,
	"GET /orgs/{org}/environments/{env}/share-links":                                    oauth.ScopeProjectsRead,
	"POST /orgs/{org}/environments/{env}/share-links":                                   oauth.ScopeProjectsWrite,
	"GET /orgs/{org}/environments/{env}/variables":                                      oauth.ScopeVariablesRead,
	"PUT /orgs/{org}/environments/{env}/variables":                                      oauth.ScopeVariablesWrite,
	"POST /orgs/{org}/environments/{env}/variables/copy":                                oauth.ScopeVariablesWrite,
	"POST /orgs/{org}/environments/{env}/variables/{variable}/reveal":                   oauth.ScopeSecretsReveal,
	"POST /orgs/{org}/environments/{env}/wake":                                          oauth.ScopeDeploy,
	"POST /orgs/{org}/github/connect":                                                   oauth.ScopeProjectsWrite,
	"GET /orgs/{org}/github/installations":                                              oauth.ScopeProjectsRead,
	"DELETE /orgs/{org}/github/installations/{installation}":                            oauth.ScopeOrgAdmin,
	"GET /orgs/{org}/github/repos":                                                      oauth.ScopeProjectsRead,
	"GET /orgs/{org}/https/":                                                            oauth.ScopeProjectsRead,
	"PUT /orgs/{org}/https/providers":                                                   oauth.ScopeOrgAdmin,
	"POST /orgs/{org}/https/providers/{provider}/test":                                  oauth.ScopeOrgAdmin,
	"POST /orgs/{org}/https/certificates":                                               oauth.ScopeOrgAdmin,
	"POST /orgs/{org}/https/certificates/{certificate}/retry":                           oauth.ScopeOrgAdmin,
	"GET /orgs/{org}/instances/{instance}/terminal":                                     oauth.ScopeTerminal,
	"GET /orgs/{org}/invitations":                                                       oauth.ScopeOrgAdmin,
	"POST /orgs/{org}/invitations":                                                      oauth.ScopeOrgAdmin,
	"DELETE /orgs/{org}/invitations/{invitation}":                                       oauth.ScopeOrgAdmin,
	"POST /orgs/{org}/invitations/{invitation}/renew":                                   oauth.ScopeOrgAdmin,
	"GET /orgs/{org}/members":                                                           oauth.ScopeOrgRead,
	"POST /orgs/{org}/members":                                                          oauth.ScopeOrgAdmin,
	"DELETE /orgs/{org}/members/{user}":                                                 oauth.ScopeOrgAdmin,
	"PATCH /orgs/{org}/members/{user}":                                                  oauth.ScopeOrgAdmin,
	"GET /orgs/{org}/notifications":                                                     oauth.ScopeOrgRead,
	"PUT /orgs/{org}/notifications":                                                     oauth.ScopeOrgAdmin,
	"GET /orgs/{org}/projects":                                                          oauth.ScopeProjectsRead,
	"POST /orgs/{org}/projects":                                                         oauth.ScopeProjectsWrite,
	"DELETE /orgs/{org}/projects/{project}":                                             oauth.ScopeProjectsDelete,
	"GET /orgs/{org}/projects/{project}":                                                oauth.ScopeProjectsRead,
	"PATCH /orgs/{org}/projects/{project}":                                              oauth.ScopeProjectsWrite,
	"GET /orgs/{org}/projects/{project}/api-tokens":                                     oauth.ScopeProjectsRead,
	"POST /orgs/{org}/projects/{project}/api-tokens":                                    oauth.ScopeAPITokensWrite,
	"DELETE /orgs/{org}/projects/{project}/api-tokens/{token}":                          oauth.ScopeAPITokensWrite,
	"GET /orgs/{org}/projects/{project}/capabilities":                                   oauth.ScopeCapabilitiesRead,
	"PUT /orgs/{org}/projects/{project}/capabilities/{name}":                            oauth.ScopeCapabilitiesWrite,
	"POST /orgs/{org}/projects/{project}/capabilities/{name}/reset-preview":             oauth.ScopeCapabilitiesReset,
	"POST /orgs/{org}/projects/{project}/compose":                                       oauth.ScopeProjectsWrite,
	"POST /orgs/{org}/projects/{project}/config/rotate-token":                           oauth.ScopeVariablesWrite,
	"GET /orgs/{org}/projects/{project}/config/tokens":                                  oauth.ScopeVariablesRead,
	"GET /orgs/{org}/projects/{project}/cron/jobs":                                      oauth.ScopeServicesRead,
	"POST /orgs/{org}/projects/{project}/cron/jobs":                                     oauth.ScopeServicesWrite,
	"DELETE /orgs/{org}/projects/{project}/cron/jobs/{job}":                             oauth.ScopeServicesWrite,
	"PATCH /orgs/{org}/projects/{project}/cron/jobs/{job}":                              oauth.ScopeServicesWrite,
	"POST /orgs/{org}/projects/{project}/cron/jobs/{job}/run":                           oauth.ScopeServicesWrite,
	"GET /orgs/{org}/projects/{project}/cron/jobs/{job}/runs":                           oauth.ScopeServicesRead,
	"GET /orgs/{org}/projects/{project}/cron/runs/{run}":                                oauth.ScopeServicesRead,
	"POST /orgs/{org}/projects/{project}/cron/runs/{run}/cancel":                        oauth.ScopeServicesWrite,
	"GET /orgs/{org}/projects/{project}/cron/runs/{run}/log":                            oauth.ScopeLogsRead,
	"GET /orgs/{org}/projects/{project}/cron/schedule":                                  oauth.ScopeServicesRead,
	"GET /orgs/{org}/projects/{project}/d2":                                             oauth.ScopeServicesRead,
	"PUT /orgs/{org}/projects/{project}/d2":                                             oauth.ScopeServicesWrite,
	"POST /orgs/{org}/projects/{project}/d2/bindings":                                   oauth.ScopeServicesWrite,
	"DELETE /orgs/{org}/projects/{project}/d2/bindings/{service}":                       oauth.ScopeServicesWrite,
	"POST /orgs/{org}/projects/{project}/d2/data":                                       oauth.ScopeDatabasesRead,
	"POST /orgs/{org}/projects/{project}/d2/query":                                      oauth.ScopeDatabasesQuery,
	"GET /orgs/{org}/projects/{project}/environments":                                   oauth.ScopeProjectsRead,
	"GET /orgs/{org}/projects/{project}/environments/{env}/alarms":                      oauth.ScopeCapabilitiesRead,
	"GET /orgs/{org}/projects/{project}/environments/{env}/alarms/dead":                 oauth.ScopeDatabasesRead,
	"POST /orgs/{org}/projects/{project}/environments/{env}/alarms/dead/purge":          oauth.ScopeDatabasesQuery,
	"POST /orgs/{org}/projects/{project}/environments/{env}/alarms/dead/replay":         oauth.ScopeDatabasesQuery,
	"GET /orgs/{org}/projects/{project}/environments/{env}/alarms/deliveries":           oauth.ScopeCapabilitiesRead,
	"GET /orgs/{org}/projects/{project}/environments/{env}/alarms/messages/{id}":        oauth.ScopeDatabasesRead,
	"DELETE /orgs/{org}/projects/{project}/environments/{env}/alarms/target":            oauth.ScopeCapabilitiesWrite,
	"PUT /orgs/{org}/projects/{project}/environments/{env}/alarms/target":               oauth.ScopeCapabilitiesWrite,
	"DELETE /orgs/{org}/projects/{project}/environments/{env}/alarms/{key}":             oauth.ScopeDatabasesQuery,
	"GET /orgs/{org}/projects/{project}/environments/{env}/config":                      oauth.ScopeVariablesRead,
	"PUT /orgs/{org}/projects/{project}/environments/{env}/config":                      oauth.ScopeVariablesWrite,
	"POST /orgs/{org}/projects/{project}/environments/{env}/config/rollback":            oauth.ScopeVariablesWrite,
	"GET /orgs/{org}/projects/{project}/environments/{env}/config/versions":             oauth.ScopeVariablesRead,
	"GET /orgs/{org}/projects/{project}/environments/{env}/config/versions/{version}":   oauth.ScopeVariablesRead,
	"GET /orgs/{org}/projects/{project}/environments/{env}/kv":                          oauth.ScopeDatabasesRead,
	"DELETE /orgs/{org}/projects/{project}/environments/{env}/kv/{key}":                 oauth.ScopeDatabasesQuery,
	"GET /orgs/{org}/projects/{project}/environments/{env}/kv/{key}":                    oauth.ScopeDatabasesRead,
	"PUT /orgs/{org}/projects/{project}/environments/{env}/kv/{key}":                    oauth.ScopeDatabasesQuery,
	"GET /orgs/{org}/projects/{project}/environments/{env}/queues":                      oauth.ScopeCapabilitiesRead,
	"POST /orgs/{org}/projects/{project}/environments/{env}/queues":                     oauth.ScopeCapabilitiesWrite,
	"DELETE /orgs/{org}/projects/{project}/environments/{env}/queues/{name}":            oauth.ScopeCapabilitiesWrite,
	"GET /orgs/{org}/projects/{project}/environments/{env}/queues/{name}":               oauth.ScopeCapabilitiesRead,
	"PATCH /orgs/{org}/projects/{project}/environments/{env}/queues/{name}":             oauth.ScopeCapabilitiesWrite,
	"GET /orgs/{org}/projects/{project}/environments/{env}/queues/{name}/deliveries":    oauth.ScopeCapabilitiesRead,
	"GET /orgs/{org}/projects/{project}/environments/{env}/queues/{name}/dlq":           oauth.ScopeDatabasesRead,
	"POST /orgs/{org}/projects/{project}/environments/{env}/queues/{name}/dlq/purge":    oauth.ScopeDatabasesQuery,
	"POST /orgs/{org}/projects/{project}/environments/{env}/queues/{name}/dlq/replay":   oauth.ScopeDatabasesQuery,
	"POST /orgs/{org}/projects/{project}/environments/{env}/queues/{name}/messages":     oauth.ScopeDatabasesQuery,
	"GET /orgs/{org}/projects/{project}/environments/{env}/queues/{name}/messages/{id}": oauth.ScopeDatabasesRead,
	"GET /orgs/{org}/projects/{project}/https":                                          oauth.ScopeProjectsRead,
	"POST /orgs/{org}/projects/{project}/https/certificates":                            oauth.ScopeOrgAdmin,
	"POST /orgs/{org}/projects/{project}/https/certificates/{certificate}/retry":        oauth.ScopeOrgAdmin,
	"PUT /orgs/{org}/projects/{project}/https/providers":                                oauth.ScopeOrgAdmin,
	"POST /orgs/{org}/projects/{project}/https/providers/{provider}/test":               oauth.ScopeOrgAdmin,
	"GET /orgs/{org}/projects/{project}/services":                                       oauth.ScopeServicesRead,
	"POST /orgs/{org}/projects/{project}/services":                                      oauth.ScopeServicesWrite,
	"GET /orgs/{org}/projects/{project}/storage":                                        oauth.ScopeCapabilitiesRead,
	"PUT /orgs/{org}/projects/{project}/storage":                                        oauth.ScopeCapabilitiesWrite,
	"POST /orgs/{org}/projects/{project}/storage/bindings":                              oauth.ScopeCapabilitiesWrite,
	"DELETE /orgs/{org}/projects/{project}/storage/bindings/{binding}":                  oauth.ScopeCapabilitiesWrite,
	"POST /orgs/{org}/projects/{project}/storage/buckets":                               oauth.ScopeCapabilitiesWrite,
	"PATCH /orgs/{org}/projects/{project}/storage/buckets/{bucket}":                     oauth.ScopeCapabilitiesWrite,
	"GET /orgs/{org}/projects/{project}/storage/buckets/{bucket}/objects":               oauth.ScopeDatabasesRead,
	"GET /orgs/{org}/projects/{project}/storage/buckets/{bucket}/objects/content":       oauth.ScopeDatabasesRead,
	"PUT /orgs/{org}/projects/{project}/storage/buckets/{bucket}/objects/content":       oauth.ScopeDatabasesQuery,
	"POST /orgs/{org}/projects/{project}/storage/buckets/{bucket}/objects/delete":       oauth.ScopeDatabasesQuery,
	"POST /orgs/{org}/projects/{project}/storage/buckets/{bucket}/presign":              oauth.ScopeDatabasesQuery,
	"GET /orgs/{org}/projects/{project}/storage/domains":                                oauth.ScopeCapabilitiesRead,
	"POST /orgs/{org}/projects/{project}/storage/domains":                               oauth.ScopeCapabilitiesWrite,
	"DELETE /orgs/{org}/projects/{project}/storage/domains/{domain}":                    oauth.ScopeCapabilitiesWrite,
	"POST /orgs/{org}/projects/{project}/storage/domains/{domain}/dns-check":            oauth.ScopeCapabilitiesWrite,
	"PUT /orgs/{org}/projects/{project}/storage/endpoint":                               oauth.ScopeCapabilitiesWrite,
	"POST /orgs/{org}/projects/{project}/storage/replicas":                              oauth.ScopeCapabilitiesWrite,
	"DELETE /orgs/{org}/projects/{project}/storage/replicas/{replica}":                  oauth.ScopeCapabilitiesWrite,
	"POST /orgs/{org}/projects/{project}/storage/replicas/{replica}/sync":               oauth.ScopeCapabilitiesWrite,
	"POST /orgs/{org}/projects/{project}/templates/{template}":                          oauth.ScopeProjectsWrite,
	"GET /orgs/{org}/projects/{project}/worker":                                         oauth.ScopeServicesRead,
	"POST /orgs/{org}/projects/{project}/worker":                                        oauth.ScopeServicesWrite,
	"PUT /orgs/{org}/projects/{project}/worker":                                         oauth.ScopeServicesWrite,
	"POST /orgs/{org}/projects/{project}/worker/deploy":                                 oauth.ScopeDeploy,
	"POST /orgs/{org}/projects/{project}/worker/invoke":                                 oauth.ScopeServicesWrite,
	"GET /orgs/{org}/projects/{project}/worker/versions":                                oauth.ScopeServicesRead,
	"GET /orgs/{org}/projects/{project}/worker/versions/{revision}":                     oauth.ScopeServicesRead,
	"GET /orgs/{org}/quota":                                                             oauth.ScopeOrgRead,
	"GET /orgs/{org}/registry-credentials":                                              oauth.ScopeOrgAdmin,
	"POST /orgs/{org}/registry-credentials":                                             oauth.ScopeOrgAdmin,
	"DELETE /orgs/{org}/registry-credentials/{credential}":                              oauth.ScopeOrgAdmin,
	"GET /orgs/{org}/registry-credentials/{credential}":                                 oauth.ScopeOrgAdmin,
	"PUT /orgs/{org}/registry-credentials/{credential}":                                 oauth.ScopeOrgAdmin,
	"DELETE /orgs/{org}/services/{service}":                                             oauth.ScopeServicesWrite,
	"GET /orgs/{org}/services/{service}":                                                oauth.ScopeServicesRead,
	"PATCH /orgs/{org}/services/{service}":                                              oauth.ScopeServicesWrite,
	"PUT /orgs/{org}/services/{service}/backup-schedule":                                oauth.ScopeServicesWrite,
	"GET /orgs/{org}/services/{service}/backups":                                        oauth.ScopeServicesRead,
	"POST /orgs/{org}/services/{service}/backups":                                       oauth.ScopeServicesWrite,
	"GET /orgs/{org}/services/{service}/build/integration":                              oauth.ScopeServicesRead,
	"GET /orgs/{org}/services/{service}/build/workflow":                                 oauth.ScopeServicesRead,
	"GET /orgs/{org}/services/{service}/check":                                          oauth.ScopeServicesRead,
	"GET /orgs/{org}/services/{service}/connection":                                     oauth.ScopeServicesRead,
	"POST /orgs/{org}/services/{service}/connection/reveal":                             oauth.ScopeSecretsReveal,
	"POST /orgs/{org}/services/{service}/data":                                          oauth.ScopeDatabasesRead,
	"GET /orgs/{org}/services/{service}/deployments":                                    oauth.ScopeServicesRead,
	"POST /orgs/{org}/services/{service}/deployments":                                   oauth.ScopeDeploy,
	"GET /orgs/{org}/services/{service}/domains":                                        oauth.ScopeServicesRead,
	"POST /orgs/{org}/services/{service}/domains":                                       oauth.ScopeServicesWrite,
	"PUT /orgs/{org}/services/{service}/external-access":                                oauth.ScopeServicesWrite,
	"POST /orgs/{org}/services/{service}/external-access/dns-check":                     oauth.ScopeServicesWrite,
	"GET /orgs/{org}/services/{service}/instances":                                      oauth.ScopeServicesRead,
	"GET /orgs/{org}/services/{service}/links":                                          oauth.ScopeServicesRead,
	"POST /orgs/{org}/services/{service}/links":                                         oauth.ScopeServicesWrite,
	"DELETE /orgs/{org}/services/{service}/links/{target}":                              oauth.ScopeServicesWrite,
	"GET /orgs/{org}/services/{service}/logs":                                           oauth.ScopeLogsRead,
	"GET /orgs/{org}/services/{service}/members":                                        oauth.ScopeServicesRead,
	"GET /orgs/{org}/services/{service}/metrics":                                        oauth.ScopeServicesRead,
	"PUT /orgs/{org}/services/{service}/preview-database":                               oauth.ScopeServicesWrite,
	"GET /orgs/{org}/services/{service}/production":                                     oauth.ScopeServicesRead,
	"POST /orgs/{org}/services/{service}/query":                                         oauth.ScopeDatabasesQuery,
	"DELETE /orgs/{org}/share-links/{share}":                                            oauth.ScopeProjectsWrite,
	"DELETE /orgs/{org}/variables/{variable}":                                           oauth.ScopeVariablesWrite,
	"GET /platform/accounts/":                                                           oauth.ScopePlatformAdmin,
	"PATCH /platform/accounts/":                                                         oauth.ScopePlatformAdmin,
	"GET /platform/accounts/users":                                                      oauth.ScopePlatformAdmin,
	"POST /platform/accounts/users/{user}/reset-password":                               oauth.ScopePlatformAdmin,
	"DELETE /platform/github-app/":                                                      oauth.ScopePlatformAdmin,
	"GET /platform/github-app/":                                                         oauth.ScopePlatformAdmin,
	"POST /platform/github-app/manifest":                                                oauth.ScopePlatformAdmin,
	"POST /platform/github-app/urls":                                                    oauth.ScopePlatformAdmin,
	"GET /platform/https/":                                                              oauth.ScopePlatformAdmin,
	"POST /platform/https/certificates":                                                 oauth.ScopePlatformAdmin,
	"POST /platform/https/certificates/{certificate}/retry":                             oauth.ScopePlatformAdmin,
	"PUT /platform/https/db-certificate":                                                oauth.ScopePlatformAdmin,
	"PUT /platform/https/default-provider":                                              oauth.ScopePlatformAdmin,
	"PUT /platform/https/providers":                                                     oauth.ScopePlatformAdmin,
	"POST /platform/https/providers/{provider}/test":                                    oauth.ScopePlatformAdmin,
	"GET /platform/https/records":                                                       oauth.ScopePlatformAdmin,
	"GET /platform/mail/":                                                               oauth.ScopePlatformAdmin,
	"PUT /platform/mail/":                                                               oauth.ScopePlatformAdmin,
	"POST /platform/mail/test":                                                          oauth.ScopePlatformAdmin,
	"GET /platform/node-cleanup/":                                                       oauth.ScopePlatformAdmin,
	"PUT /platform/node-cleanup/":                                                       oauth.ScopePlatformAdmin,
	"DELETE /platform/node-cleanup/nodes/{node}/volumes/{name}":                         oauth.ScopePlatformAdmin,
	"POST /platform/node-cleanup/run":                                                   oauth.ScopePlatformAdmin,
	"GET /platform/orgs/":                                                               oauth.ScopePlatformAdmin,
	"DELETE /platform/panel-domain/":                                                    oauth.ScopePlatformAdmin,
	"GET /platform/panel-domain/":                                                       oauth.ScopePlatformAdmin,
	"PUT /platform/panel-domain/":                                                       oauth.ScopePlatformAdmin,
	"POST /platform/panel-domain/dns-check":                                             oauth.ScopePlatformAdmin,
	"POST /platform/panel-domain/switch":                                                oauth.ScopePlatformAdmin,
	"GET /templates":                                                                    oauth.ScopeProjectsRead,
	"GET /updates/":                                                                     oauth.ScopePlatformAdmin,
	"POST /updates/agents":                                                              oauth.ScopePlatformAdmin,
	"POST /updates/check":                                                               oauth.ScopePlatformAdmin,
	"PATCH /updates/settings":                                                           oauth.ScopePlatformAdmin,
	"POST /updates/upgrade":                                                             oauth.ScopePlatformAdmin,
}

// requireScope enforces bearerScopes for OAuth requests; cookie sessions pass through.
func (s *server) requireScope(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b := auth.BearerFrom(r.Context())
		if b == nil {
			next.ServeHTTP(w, r)
			return
		}
		rctx := chi.NewRouteContext()
		pattern := s.mux.Find(rctx, r.Method, r.URL.Path)
		if pattern == "" { // the router answers 404 or 405
			next.ServeHTTP(w, r)
			return
		}
		scope, ok := bearerScopes[r.Method+" "+strings.TrimPrefix(pattern, apiPrefix)]
		if !ok {
			s.writeError(w, r, &Error{Status: http.StatusForbidden, Code: codeForbidden,
				Message: "this endpoint needs a browser session and is not available to CLI tokens"})
			return
		}
		if !b.HasScope(scope) {
			s.writeError(w, r, &Error{Status: http.StatusForbidden, Code: codeForbidden, RequiredScope: scope,
				Message: "the CLI sign-in was not granted " + scope + "; run `berth login` again to grant it"})
			return
		}
		if sc, _ := oauth.LookupScope(scope); sc.HighRisk {
			// High-risk use is recorded whether or not the handler audits its own action.
			meta := map[string]any{"grant_id": b.GrantID, "scope": scope, "route": r.Method + " " + pattern}
			// Only into an org the user still belongs to; RequireMember turns the rest away.
			if org := rctx.URLParam("org"); org != "" && b.HasOrg(org) && s.isMember(r, org, b.User.ID) {
				s.audit(r, s.d.Store.Org(org), "oauth.scope_used", "user:"+b.User.ID, meta)
			} else {
				s.log.InfoContext(r.Context(), "oauth high-risk scope used", "user", b.User.ID, "grant_id", b.GrantID, "scope", scope, "route", meta["route"])
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (s *server) isMember(r *http.Request, org, userID string) bool {
	_, err := s.d.Store.System().Membership(r.Context(), org, userID)
	return err == nil
}
