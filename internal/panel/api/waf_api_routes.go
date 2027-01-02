package api

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/go-chi/chi/v5"
)

// API routes (docs/WAF.md "API routes"): which methods and body types one route takes. They are
// stored with the project's WAF settings; what is here helps to get them right before they count.

type wafAPIRoutesReporter interface {
	APIRoutesUnsupported(context.Context) ([]string, error)
}

// reconcileAPIRoutes normalizes the routes of a PUT and gives new ones an ID. An ID that is not
// stored is replaced: it is the server's to hand out.
func reconcileAPIRoutes(cur, in []core.WAFAPIRoute) []core.WAFAPIRoute {
	var out []core.WAFAPIRoute
	for _, r := range in {
		r = r.Normalized()
		if r.ID == "" || !slices.ContainsFunc(cur, func(o core.WAFAPIRoute) bool { return o.ID == r.ID }) {
			r.ID = ids.New("wfa_")
		}
		out = append(out, r)
	}
	return out
}

// checkAPIRouteServices refuses a route of a service that is not the project's. Routes of a
// service that is gone stay as they are: they match nothing.
func (s *server) checkAPIRouteServices(ctx context.Context, os store.OrgStore, project string, cur, next []core.WAFAPIRoute) error {
	for _, r := range next {
		if r.ServiceID == "" || slices.ContainsFunc(cur, func(o core.WAFAPIRoute) bool { return o.ID == r.ID && o.ServiceID == r.ServiceID }) {
			continue
		}
		if err := s.projectService(ctx, os, project, r.ServiceID); err != nil {
			return err
		}
	}
	return nil
}

func (s *server) apiRoutesWarning(ctx context.Context, v core.WAFSettings) string {
	if len(v.APIRoutes) == 0 && !slices.ContainsFunc(v.Exclusions, func(x core.WAFExclusion) bool { return x.PathMatch != "" }) {
		return ""
	}
	rep, ok := s.d.WAF.(wafAPIRoutesReporter)
	if !ok {
		return ""
	}
	nodes, err := rep.APIRoutesUnsupported(ctx)
	if err != nil || len(nodes) == 0 {
		return ""
	}
	return "API routes and exact exclusion paths are not applied on ingress nodes whose agent is too old: " + strings.Join(nodes, ", ") + ". Upgrade the agent."
}

// previewWAFAPIRoutes tells what would happen to a request with the routes given (or the stored
// ones), without saving anything.
func (s *server) previewWAFAPIRoutes(w http.ResponseWriter, r *http.Request) {
	if !s.wafAvailable(w, r) {
		return
	}
	var in struct {
		APIRoutes   *[]core.WAFAPIRoute `json:"api_routes"`
		Kind        string              `json:"kind"` // production | previews
		ServiceID   string              `json:"service_id"`
		Method      string              `json:"method"`
		Path        string              `json:"path"`
		ContentType string              `json:"content_type"`
	}
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	os, project := s.org(r), chi.URLParam(r, "project")
	v, err := os.WAFSettings(r.Context(), project)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if in.APIRoutes != nil {
		next := make([]core.WAFAPIRoute, 0, len(*in.APIRoutes))
		for _, a := range *in.APIRoutes {
			next = append(next, a.Normalized())
		}
		if err := core.ValidateWAFAPIRoutes(next); err != nil {
			s.writeError(w, r, invalid("api_routes", err.Error()))
			return
		}
		v.APIRoutes = next
	}
	path, _, _ := strings.Cut(in.Path, "?")
	if !strings.HasPrefix(path, "/") || len(path) > 2048 || in.Method == "" || len(in.Method) > 16 || len(in.ContentType) > 256 {
		s.writeError(w, r, invalid("request", "method and a path starting with / are required"))
		return
	}
	kind := core.EnvPreview
	if in.Kind == "" || in.Kind == "production" {
		kind = core.EnvProduction
	}
	writeJSON(w, http.StatusOK, core.PreviewWAFAPIRoute(*v, kind, in.ServiceID, in.Method, path, in.ContentType))
}

// observedRoute is a group of recorded requests the rule set refused, or would have, for their
// method or content type alone.
type observedRoute struct {
	ServiceID     string    `json:"service_id"`
	EnvironmentID string    `json:"environment_id"`
	Method        string    `json:"method"`
	Route         string    `json:"route"`
	ContentType   string    `json:"content_type"`
	Rules         []int     `json:"rules"`
	Events        int       `json:"events"`
	Requests      int       `json:"requests"`
	Last          time.Time `json:"last"`
	// Covered: the settings in force would let it through by now.
	Covered bool `json:"covered"`
}

// protocolOnly also takes a text/plain body the rule set read as a form with a line break in it
// (921150): JSON over several lines looks like that until a route says it is JSON.
func protocolOnly(e core.WAFEvent) bool {
	ms := e.Matches
	if e.ContentType == "text/plain" {
		ms = slices.DeleteFunc(slices.Clone(ms), func(m core.WAFMatch) bool { return m.RuleID == 921150 })
	}
	return len(ms) > 0 && core.WAFEventKind(ms) == core.WAFKindProtocol
}

const maxObservedEvents = 1000

// getWAFObservedRoutes lists them from the newest events, so a route is made from what was seen
// rather than from a guess. They are suggestions: a scanner's requests look the same.
func (s *server) getWAFObservedRoutes(w http.ResponseWriter, r *http.Request) {
	if !s.wafAvailable(w, r) {
		return
	}
	os, project := s.org(r), chi.URLParam(r, "project")
	v, err := os.WAFSettings(r.Context(), project)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	kinds := map[string]core.EnvKind{}
	type key struct{ service, env, method, route, ct string }
	groups := map[key]*observedRoute{}
	read, truncated := 0, false
	for _, rule := range []int{920420, 911100} {
		before := ""
		for n := 0; n < maxObservedEvents; n += 200 {
			es, err := s.wafEvents(r.Context(), os, core.WAFEventFilter{ProjectID: project, RuleID: rule, Before: before, Limit: 200})
			if err != nil {
				s.writeError(w, r, err)
				return
			}
			for _, e := range es {
				before = e.ID
				read++
				if !protocolOnly(e) || e.Route == "" || e.Route == "*" || rule == 911100 && slices.ContainsFunc(e.Matches, func(m core.WAFMatch) bool { return m.RuleID == 920420 }) {
					continue
				}
				k := key{e.ServiceID, e.EnvironmentID, e.Method, e.Route, e.ContentType}
				g := groups[k]
				if g == nil {
					g = &observedRoute{ServiceID: k.service, EnvironmentID: k.env, Method: k.method, Route: k.route, ContentType: k.ct}
					groups[k] = g
				}
				g.Events++
				g.Requests += max(e.Count, 1)
				if e.At.After(g.Last) {
					g.Last = e.At
				}
				for _, m := range e.Matches {
					if !slices.Contains(g.Rules, m.RuleID) {
						g.Rules = append(g.Rules, m.RuleID)
					}
				}
			}
			if len(es) < 200 {
				break
			}
			truncated = truncated || n+200 >= maxObservedEvents
		}
	}
	items := make([]observedRoute, 0, len(groups))
	for _, g := range groups {
		kind, ok := kinds[g.EnvironmentID]
		if !ok {
			env, err := os.Environment(r.Context(), g.EnvironmentID)
			if err != nil {
				continue
			}
			kind = env.Kind
			kinds[g.EnvironmentID] = kind
		}
		p := core.PreviewWAFAPIRoute(*v, kind, g.ServiceID, g.Method, g.Route, g.ContentType)
		g.Covered = p.MethodAllowed && p.TypeAllowed
		slices.Sort(g.Rules)
		items = append(items, *g)
	}
	slices.SortFunc(items, func(a, b observedRoute) int {
		if a.Requests != b.Requests {
			return b.Requests - a.Requests
		}
		return b.Last.Compare(a.Last)
	})
	if len(items) > 50 {
		items, truncated = items[:50], true
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "events": read, "truncated": truncated})
}
