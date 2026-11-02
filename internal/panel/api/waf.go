package api

import (
	"context"
	"net/http"
	"strconv"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/waf"
	"github.com/go-chi/chi/v5"
)

type WAFManager interface {
	View(context.Context) (*waf.View, error)
	Settings(context.Context) (core.WAFPlatform, error)
	Put(context.Context, core.WAFPlatform) error
	Kick()
	Reinstall()
}

func (s *server) wafAvailable(w http.ResponseWriter, r *http.Request) bool {
	if id := chi.URLParam(r, "project"); id != "" {
		if _, err := s.org(r).Project(r.Context(), id); err != nil {
			s.writeError(w, r, err)
			return false
		}
	}
	if s.d.WAF == nil {
		s.writeError(w, r, unavailable("WAF"))
		return false
	}
	w.Header().Set("Cache-Control", "no-store")
	return true
}
func (s *server) getPlatformWAF(w http.ResponseWriter, r *http.Request) {
	if !s.wafAvailable(w, r) {
		return
	}
	v, e := s.d.WAF.View(r.Context())
	if e != nil {
		s.writeError(w, r, e)
		return
	}
	writeJSON(w, 200, v)
}
func (s *server) putPlatformWAF(w http.ResponseWriter, r *http.Request) {
	if !s.wafAvailable(w, r) {
		return
	}
	v := core.DefaultWAFPlatform()
	if e := decode(w, r, &v, defaultBodyLimit); e != nil {
		s.writeError(w, r, e)
		return
	}
	if e := v.Validate(); e != nil {
		s.writeError(w, r, invalid("settings", e.Error()))
		return
	}
	if e := s.d.WAF.Put(r.Context(), v); e != nil {
		s.writeError(w, r, e)
		return
	}
	s.auditPlatform(r, "platform.waf.update", map[string]any{"enabled": v.Enabled, "max_paranoia": v.MaxParanoia})
	s.getPlatformWAF(w, r)
}
func (s *server) reinstallWAF(w http.ResponseWriter, r *http.Request) {
	if !s.wafAvailable(w, r) {
		return
	}
	s.d.WAF.Reinstall()
	s.auditPlatform(r, "platform.waf.reinstall", nil)
	writeJSON(w, 202, map[string]bool{"accepted": true})
}
func (s *server) getProjectWAF(w http.ResponseWriter, r *http.Request) {
	if !s.wafAvailable(w, r) {
		return
	}
	v, e := s.org(r).WAFSettings(r.Context(), chi.URLParam(r, "project"))
	if e != nil {
		s.writeError(w, r, e)
		return
	}
	p, e := s.d.WAF.Settings(r.Context())
	if e != nil {
		s.writeError(w, r, e)
		return
	}
	writeJSON(w, 200, map[string]any{"settings": v, "platform_enabled": p.Enabled, "max_paranoia": p.MaxParanoia, "allow_block_mode": p.AllowBlockMode, "effective": map[string]any{"production": core.EffectiveWAF(p, *v, core.EnvProduction, nil), "previews": core.EffectiveWAF(p, *v, core.EnvPreview, nil)}})
}
func (s *server) putProjectWAF(w http.ResponseWriter, r *http.Request) {
	if !s.wafAvailable(w, r) {
		return
	}
	os := s.org(r)
	id := chi.URLParam(r, "project")
	current, e := os.WAFSettings(r.Context(), id)
	if e != nil {
		s.writeError(w, r, e)
		return
	}
	v := *current
	if e = decode(w, r, &v, defaultBodyLimit); e != nil {
		s.writeError(w, r, e)
		return
	}
	if e = v.Validate(); e != nil {
		s.writeError(w, r, invalid("settings", e.Error()))
		return
	}
	p, e := s.d.WAF.Settings(r.Context())
	if e != nil {
		s.writeError(w, r, e)
		return
	}
	if !p.Enabled && (v.Production.Enabled || v.Previews.Enabled) {
		s.writeError(w, r, conflict("the platform WAF is disabled"))
		return
	}
	for _, pair := range []struct {
		old  core.WAFEnvironment
		next *core.WAFEnvironment
	}{{current.Production, &v.Production}, {current.Previews, &v.Previews}} {
		if !pair.old.Enabled && pair.next.Enabled {
			pair.next.Mode = "log"
		}
	}
	for i := range v.Exclusions {
		if v.Exclusions[i].ID == "" {
			v.Exclusions[i].ID = ids.New("wfx_")
		}
	}
	if e = os.PutWAFSettings(r.Context(), id, v); e != nil {
		s.writeError(w, r, e)
		return
	}
	s.audit(r, os, "project.waf.update", "project:"+id, nil)
	if s.d.Routes != nil {
		if e = s.d.Routes.RefreshRoutes(r.Context()); e != nil {
			writeJSON(w, 200, map[string]any{"settings": v, "platform_enabled": p.Enabled, "max_paranoia": p.MaxParanoia, "allow_block_mode": p.AllowBlockMode, "effective": map[string]any{"production": core.EffectiveWAF(p, v, core.EnvProduction, nil), "previews": core.EffectiveWAF(p, v, core.EnvPreview, nil)}, "routes_warning": "WAF settings saved; some ingress nodes have not confirmed them yet"})
			return
		}
	}
	s.getProjectWAF(w, r)
}
func (s *server) addWAFExclusion(w http.ResponseWriter, r *http.Request) {
	if !s.wafAvailable(w, r) {
		return
	}
	os := s.org(r)
	id := chi.URLParam(r, "project")
	v, e := os.WAFSettings(r.Context(), id)
	if e != nil {
		s.writeError(w, r, e)
		return
	}
	var x core.WAFExclusion
	if e = decode(w, r, &x, defaultBodyLimit); e != nil {
		s.writeError(w, r, e)
		return
	}
	x.ID = ids.New("wfx_")
	v.Exclusions = append(v.Exclusions, x)
	if e = v.Validate(); e != nil {
		s.writeError(w, r, invalid("exclusions", e.Error()))
		return
	}
	if e = os.PutWAFSettings(r.Context(), id, *v); e != nil {
		s.writeError(w, r, e)
		return
	}
	s.audit(r, os, "project.waf.exclusion_add", "project:"+id, map[string]any{"rule_id": x.RuleID})
	s.routesChanged(r.Context())
	writeJSON(w, 201, x)
}
func (s *server) deleteWAFExclusion(w http.ResponseWriter, r *http.Request) {
	if !s.wafAvailable(w, r) {
		return
	}
	os := s.org(r)
	id := chi.URLParam(r, "project")
	v, e := os.WAFSettings(r.Context(), id)
	if e != nil {
		s.writeError(w, r, e)
		return
	}
	xs := []core.WAFExclusion{}
	found := false
	for _, x := range v.Exclusions {
		if x.ID == chi.URLParam(r, "exclusion") {
			found = true
		} else {
			xs = append(xs, x)
		}
	}
	if !found {
		s.writeError(w, r, core.ErrNotFound)
		return
	}
	v.Exclusions = xs
	if e = os.PutWAFSettings(r.Context(), id, *v); e != nil {
		s.writeError(w, r, e)
		return
	}
	s.audit(r, os, "project.waf.exclusion_delete", "project:"+id, nil)
	s.routesChanged(r.Context())
	w.WriteHeader(204)
}
func (s *server) getWAFEvents(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	q := r.URL.Query()
	limit := 50
	if q.Get("limit") != "" {
		var e error
		limit, e = strconv.Atoi(q.Get("limit"))
		if e != nil || limit < 1 || limit > 200 {
			s.writeError(w, r, invalid("limit", "must be 1–200"))
			return
		}
	}
	rule := 0
	if q.Get("rule_id") != "" {
		var e error
		rule, e = strconv.Atoi(q.Get("rule_id"))
		if e != nil || rule < 900000 || rule > 999999 {
			s.writeError(w, r, invalid("rule_id", "invalid CRS rule ID"))
			return
		}
	}
	f := core.WAFEventFilter{ProjectID: chi.URLParam(r, "project"), EnvironmentID: q.Get("env"), ServiceID: q.Get("service"), Action: q.Get("action"), RequestID: q.Get("request_id"), Before: q.Get("before"), RuleID: rule, Limit: limit}
	es, e := s.org(r).WAFEvents(r.Context(), f)
	if e != nil {
		s.writeError(w, r, e)
		return
	}
	next := ""
	if len(es) == limit {
		next = es[len(es)-1].ID
	}
	writeJSON(w, 200, map[string]any{"items": es, "next": next})
}

func (s *server) getWAFStats(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	v, e := s.org(r).WAFStats(r.Context(), chi.URLParam(r, "project"))
	if e != nil {
		s.writeError(w, r, e)
		return
	}
	writeJSON(w, 200, v)
}
