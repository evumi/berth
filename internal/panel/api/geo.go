package api

import (
	"context"
	"net/http"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/georouting"
	"github.com/go-chi/chi/v5"
)

type GeoManager interface {
	View(context.Context) (*georouting.View, error)
	Put(context.Context, core.GeoPlatform) error
	Kick()
}

func (s *server) getPlatformGeo(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.d.Geo == nil {
		s.writeError(w, r, unavailable("geographic routing"))
		return
	}
	v, err := s.d.Geo.View(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, 200, v)
}
func (s *server) putPlatformGeo(w http.ResponseWriter, r *http.Request) {
	if s.d.Geo == nil {
		s.writeError(w, r, unavailable("geographic routing"))
		return
	}
	var p core.GeoPlatform
	if err := decode(w, r, &p, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := p.Validate(); err != nil {
		s.writeError(w, r, invalid("settings", "invalid country or region rules"))
		return
	}
	if err := s.d.Geo.Put(r.Context(), p); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.auditPlatform(r, "platform.geo.update", map[string]any{"enabled": p.Enabled, "city": p.City})
	s.getPlatformGeo(w, r)
}
func (s *server) getServiceGeo(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if _, err := s.org(r).Service(r.Context(), chi.URLParam(r, "service")); err != nil {
		s.writeError(w, r, err)
		return
	}
	v, err := s.org(r).ServiceGeoRouting(r.Context(), chi.URLParam(r, "service"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	state := "unavailable"
	if s.d.Geo != nil {
		p, err := s.d.Geo.View(r.Context())
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		state = p.State
	}
	writeJSON(w, 200, map[string]any{"settings": v, "platform_state": state})
}
func (s *server) putServiceGeo(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "service")
	svc, err := s.org(r).Service(r.Context(), id)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var v core.ServiceGeoRouting
	if err := decode(w, r, &v, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if (v.Production || v.Previews) && (svc.Platform != "" || !svc.Public || svc.Port == 0 || svc.Source.Type == core.SourceDatabase || len(svc.Volumes) > 0 || svc.Stateful) {
		s.writeError(w, r, invalid("settings", "geographic routing requires a public stateless HTTP service"))
		return
	}
	if err := s.org(r).PutServiceGeoRouting(r.Context(), id, v); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.auditTarget(r, "service.geo.update", "service:"+id, map[string]any{"production": v.Production, "previews": v.Previews})
	if s.d.Geo != nil {
		s.d.Geo.Kick()
	}
	s.getServiceGeo(w, r)
}
