package api

import (
	"net/http"
	"time"
)

// platformOrgsLimit caps GET /platform/orgs: organizations are platform-wide and few by
// nature, so this is a safety valve against an unbounded response, not pagination.
const platformOrgsLimit = 500

// platformOrg is one row of GET /platform/orgs: just enough to build an organization picker
// (e.g. "share this DNS provider with these organizations", docs §3.2) without exposing
// quotas or any tenant data across the admin boundary.
type platformOrg struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Slug      string `json:"slug"`
	CreatedAt string `json:"created_at"`
	// DemoSandboxExempt: demo mode's sandbox limits are lifted for this organization.
	DemoSandboxExempt bool `json:"demo_sandbox_exempt"`
}

// getPlatformOrgs lists every organization for the platform admin UI, sorted by name. It is
// the platform-admin counterpart to the per-user /orgs list: it exists so the admin UI no
// longer needs a free-text org id field to build shared_org_ids (docs/API.md §"Platform
// preview HTTPS").
func (s *server) getPlatformOrgs(w http.ResponseWriter, r *http.Request) {
	orgs, err := s.d.Store.System().ListOrgs(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	truncated := len(orgs) > platformOrgsLimit
	if truncated {
		orgs = orgs[:platformOrgsLimit]
	}
	out := make([]platformOrg, len(orgs))
	for i, o := range orgs {
		out[i] = platformOrg{ID: o.ID, Name: o.Name, Slug: o.Slug, CreatedAt: o.CreatedAt.UTC().Format(time.RFC3339), DemoSandboxExempt: o.DemoSandboxExempt}
	}
	resp := map[string]any{"items": out}
	if truncated {
		resp["truncated"] = true
	}
	writeJSON(w, http.StatusOK, resp)
}
