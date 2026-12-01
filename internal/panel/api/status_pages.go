package api

import (
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/auth"
	"github.com/evumi/berth/internal/panel/statuspage"
)

func (s *server) statusPageRoutes(r chi.Router) {
	r.With(s.requireOrgWide).Get("/status-pages", s.listStatusPages)
	r.With(s.requireOrgEng).Post("/status-pages", s.createStatusPage)
	r.With(s.requireOrgWide).Get("/status-pages/{page}", s.getStatusPage)
	r.With(s.requireOrgEng).Patch("/status-pages/{page}", s.updateStatusPage)
	r.With(s.requireOrgEng).Delete("/status-pages/{page}", s.deleteStatusPage)
	r.With(s.requireOrgEng).Put("/status-pages/{page}/items", s.replaceStatusPageItems)
	r.With(s.requireOrgEng).Post("/status-pages/{page}/incidents", s.createStatusIncident)
	r.With(s.requireOrgEng).Patch("/status-pages/{page}/incidents/{incident}", s.updateStatusIncident)
	r.With(s.requireOrgEng).Delete("/status-pages/{page}/incidents/{incident}", s.deleteStatusIncident)
	r.With(s.requireOrgEng).Post("/status-pages/{page}/incidents/{incident}/updates", s.addStatusIncidentUpdate)
}

func (s *server) statusPagesReady(w http.ResponseWriter, r *http.Request) bool {
	if s.d.StatusPages == nil {
		s.writeError(w, r, unavailable("status pages"))
		return false
	}
	return true
}

func (s *server) isOrgOwner(r *http.Request) bool {
	m := auth.MembershipFrom(r.Context())
	return m != nil && m.Role == core.RoleOwner
}

func (s *server) actorID(r *http.Request) string {
	if u := s.user(r); u != nil {
		return u.ID
	}
	return ""
}

func statusPageAuditMeta(p statuspage.PageView) map[string]any {
	return map[string]any{
		"slug":            p.Slug,
		"title":           p.Title,
		"custom_domain":   p.CustomDomain,
		"enabled":         p.Enabled,
		"show_uptime_pct": p.ShowUptimePct,
		"show_latency":    p.ShowLatency,
	}
}

func (s *server) listStatusPages(w http.ResponseWriter, r *http.Request) {
	if !s.statusPagesReady(w, r) {
		return
	}
	list, err := s.d.StatusPages.List(r.Context(), s.org(r).OrgID())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, items(list))
}

func (s *server) getStatusPage(w http.ResponseWriter, r *http.Request) {
	if !s.statusPagesReady(w, r) {
		return
	}
	detail, err := s.d.StatusPages.Get(r.Context(), s.org(r).OrgID(), chi.URLParam(r, "page"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, detail)
}

func (s *server) createStatusPage(w http.ResponseWriter, r *http.Request) {
	if !s.statusPagesReady(w, r) {
		return
	}
	var in statuspage.PageInput
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	os := s.org(r)
	detail, err := s.d.StatusPages.Create(r.Context(), os.OrgID(), in, s.isOrgOwner(r))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "status_page.create", "status_page:"+detail.ID, statusPageAuditMeta(detail.PageView))
	writeJSON(w, http.StatusCreated, detail)
}

func (s *server) updateStatusPage(w http.ResponseWriter, r *http.Request) {
	if !s.statusPagesReady(w, r) {
		return
	}
	var in statuspage.PageInput
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	os := s.org(r)
	detail, err := s.d.StatusPages.Update(r.Context(), os.OrgID(), chi.URLParam(r, "page"), in, s.isOrgOwner(r))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "status_page.update", "status_page:"+detail.ID, statusPageAuditMeta(detail.PageView))
	writeJSON(w, http.StatusOK, detail)
}

func (s *server) deleteStatusPage(w http.ResponseWriter, r *http.Request) {
	if !s.statusPagesReady(w, r) {
		return
	}
	os := s.org(r)
	cur, err := s.d.StatusPages.Delete(r.Context(), os.OrgID(), chi.URLParam(r, "page"), s.isOrgOwner(r))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "status_page.delete", "status_page:"+cur.ID, map[string]any{
		"slug": cur.Slug, "custom_domain": cur.CustomDomain,
	})
	noContent(w)
}

func (s *server) replaceStatusPageItems(w http.ResponseWriter, r *http.Request) {
	if !s.statusPagesReady(w, r) {
		return
	}
	var in struct {
		Items []statuspage.ItemInput `json:"items"`
	}
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	os := s.org(r)
	pageID := chi.URLParam(r, "page")
	saved, err := s.d.StatusPages.ReplaceItems(r.Context(), os.OrgID(), pageID, in.Items)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "status_page.items_update", "status_page:"+pageID, map[string]any{"count": len(saved)})
	writeJSON(w, http.StatusOK, items(saved))
}

func (s *server) createStatusIncident(w http.ResponseWriter, r *http.Request) {
	if !s.statusPagesReady(w, r) {
		return
	}
	var in statuspage.IncidentInput
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	os := s.org(r)
	pageID := chi.URLParam(r, "page")
	inc, err := s.d.StatusPages.CreateIncident(r.Context(), os.OrgID(), pageID, in, s.actorID(r))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "status_page.incident_create", "status_incident:"+inc.ID, map[string]any{
		"page_id": pageID, "status": inc.Status, "impact": inc.Impact,
	})
	writeJSON(w, http.StatusCreated, inc)
}

func (s *server) updateStatusIncident(w http.ResponseWriter, r *http.Request) {
	if !s.statusPagesReady(w, r) {
		return
	}
	var in statuspage.IncidentInput
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	os := s.org(r)
	pageID := chi.URLParam(r, "page")
	incID := chi.URLParam(r, "incident")
	inc, err := s.d.StatusPages.UpdateIncident(r.Context(), os.OrgID(), pageID, incID, in)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "status_page.incident_update", "status_incident:"+inc.ID, map[string]any{
		"page_id": pageID, "status": inc.Status, "impact": inc.Impact,
	})
	writeJSON(w, http.StatusOK, inc)
}

func (s *server) deleteStatusIncident(w http.ResponseWriter, r *http.Request) {
	if !s.statusPagesReady(w, r) {
		return
	}
	os := s.org(r)
	pageID := chi.URLParam(r, "page")
	incID := chi.URLParam(r, "incident")
	if err := s.d.StatusPages.DeleteIncident(r.Context(), os.OrgID(), pageID, incID); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "status_page.incident_delete", "status_incident:"+incID, map[string]any{"page_id": pageID})
	noContent(w)
}

func (s *server) addStatusIncidentUpdate(w http.ResponseWriter, r *http.Request) {
	if !s.statusPagesReady(w, r) {
		return
	}
	var in statuspage.IncidentUpdateInput
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	os := s.org(r)
	pageID := chi.URLParam(r, "page")
	incID := chi.URLParam(r, "incident")
	inc, err := s.d.StatusPages.AddIncidentUpdate(r.Context(), os.OrgID(), pageID, incID, in, s.actorID(r))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "status_page.incident_update_add", "status_incident:"+inc.ID, map[string]any{
		"page_id": pageID, "status": inc.Status,
	})
	writeJSON(w, http.StatusCreated, inc)
}

// ---------- public unauthenticated endpoints ----------

func (s *server) publicStatusPage(w http.ResponseWriter, r *http.Request) {
	if !s.statusPagesReady(w, r) {
		return
	}
	entry, err := s.d.StatusPages.Public(r.Context(), chi.URLParam(r, "slug"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeCachedPublic(w, r, "application/json", entry.ETag, entry.JSON)
}

func (s *server) publicStatusFeed(w http.ResponseWriter, r *http.Request) {
	if !s.statusPagesReady(w, r) {
		return
	}
	entry, err := s.d.StatusPages.Public(r.Context(), chi.URLParam(r, "slug"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeCachedPublic(w, r, "application/atom+xml; charset=utf-8", entry.AtomETag, entry.Atom)
}

func writeCachedPublic(w http.ResponseWriter, r *http.Request, contentType, etag string, body []byte) {
	w.Header().Set("Cache-Control", statuspage.PublicCacheControl)
	w.Header().Set("ETag", etag)
	if etagMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

func etagMatches(inm, etag string) bool {
	if inm == "" || etag == "" {
		return false
	}
	target := strings.TrimPrefix(strings.TrimSpace(etag), "W/")
	for part := range strings.SplitSeq(inm, ",") {
		p := strings.TrimSpace(part)
		if p == "*" {
			return true
		}
		if strings.TrimPrefix(p, "W/") == target {
			return true
		}
	}
	return false
}
