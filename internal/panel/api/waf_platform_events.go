package api

import (
	"cmp"
	"context"
	"net/http"
	"slices"
	"strconv"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// platformWAFEvent is a project event plus the names an admin needs to place it. Org and
// project IDs are already part of core.WAFEvent.
type platformWAFEvent struct {
	core.WAFEvent
	OrgName         string `json:"org_name"`
	ProjectName     string `json:"project_name"`
	ServiceName     string `json:"service_name"`
	EnvironmentName string `json:"environment_name"`
}

// getPlatformWAFEvents lists matching events across the platform, newest first. It reads
// each organization through its own org-scoped store (no unscoped tenant query exists) and
// merges the pages. Event IDs start with the event time in nanoseconds, so they order the
// merge and double as the cursor: a project's page is its newest `limit` events below the
// cursor, so the newest `limit` of the union are always among the pages.
func (s *server) getPlatformWAFEvents(w http.ResponseWriter, r *http.Request) {
	if !s.wafAvailable(w, r) {
		return
	}
	q := r.URL.Query()
	action := q.Get("action")
	if action != "" && action != "block" && action != "log" {
		s.writeError(w, r, invalid("action", "must be block or log"))
		return
	}
	limit := 50
	if v := q.Get("limit"); v != "" {
		var err error
		if limit, err = strconv.Atoi(v); err != nil || limit < 1 || limit > 200 {
			s.writeError(w, r, invalid("limit", "must be 1–200"))
			return
		}
	}
	ctx := r.Context()
	orgs, err := s.d.Store.System().ListOrgs(ctx)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	out := []platformWAFEvent{}
	for _, o := range orgs {
		if want := q.Get("org"); want != "" && o.ID != want {
			continue
		}
		os := s.d.Store.Org(o.ID)
		projects, err := os.Projects(ctx)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		for _, p := range projects {
			es, err := os.WAFEvents(ctx, core.WAFEventFilter{ProjectID: p.ID, Action: action, RequestID: q.Get("request_id"), Before: q.Get("before"), Limit: limit})
			if err != nil {
				s.writeError(w, r, err)
				return
			}
			if len(es) == 0 {
				continue
			}
			names, err := wafNames(ctx, os, p.ID)
			if err != nil {
				s.writeError(w, r, err)
				return
			}
			for _, e := range es {
				out = append(out, platformWAFEvent{WAFEvent: e, OrgName: o.Name, ProjectName: p.Name, ServiceName: names[e.ServiceID], EnvironmentName: names[e.EnvironmentID]})
			}
		}
	}
	slices.SortFunc(out, func(a, b platformWAFEvent) int { return cmp.Compare(b.ID, a.ID) })
	next := ""
	if len(out) > limit {
		out = out[:limit]
		next = out[limit-1].ID
	}
	writeJSON(w, 200, map[string]any{"items": out, "next": next})
}

// wafNames maps a project's service and environment IDs to their names.
func wafNames(ctx context.Context, os store.OrgStore, project string) (map[string]string, error) {
	names := map[string]string{}
	svcs, err := os.Services(ctx, project)
	if err != nil {
		return nil, err
	}
	for _, v := range svcs {
		names[v.ID] = v.Name
	}
	envs, err := os.Environments(ctx, project)
	if err != nil {
		return nil, err
	}
	for _, v := range envs {
		names[v.ID] = v.Name
	}
	return names, nil
}
