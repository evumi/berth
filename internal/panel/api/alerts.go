package api

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/alerts"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/panel/uptime"
)

// Alerts is the alert rule manager (*alerts.Manager). Nil: its routes answer 503.
type Alerts interface {
	Kinds(ctx context.Context, orgID string) ([]alerts.KindInfo, error)
	Rules(ctx context.Context, orgID string) ([]alerts.Rule, error)
	CreateRule(ctx context.Context, orgID string, in alerts.RuleInput) (*alerts.Rule, error)
	UpdateRule(ctx context.Context, orgID, id string, in alerts.RuleInput) (*alerts.Rule, error)
	DeleteRule(ctx context.Context, orgID, id string) (*alerts.Rule, error)
	Incidents(ctx context.Context, orgID, state string, limit int, before time.Time, beforeID string) ([]alerts.Incident, error)
}

// Uptime is the uptime monitor manager (*uptime.Manager). Nil: its routes answer 503.
type Uptime interface {
	Monitors(ctx context.Context, orgID string) ([]uptime.Monitor, error)
	Monitor(ctx context.Context, orgID, id string) (*uptime.MonitorDetail, error)
	Create(ctx context.Context, orgID string, in uptime.Input, by string) (*uptime.Monitor, error)
	Update(ctx context.Context, orgID, id string, in uptime.Input) (*uptime.Monitor, error)
	Delete(ctx context.Context, orgID, id string) (*store.UptimeMonitor, error)
	ServiceMonitors(ctx context.Context, orgID, serviceID, envID string) ([]uptime.Monitor, error)
	MonitorDomain(ctx context.Context, orgID, serviceID, domainID, by string) (*uptime.Monitor, error)
}

func (s *server) alertRoutes(r chi.Router) {
	member := s.mw.RequireRole(core.RoleMember)
	owner := s.mw.RequireRole(core.RoleOwner)
	r.Get("/alerts/kinds", s.alertKinds)
	r.Get("/alerts/rules", s.listAlertRules)
	r.With(owner).Post("/alerts/rules", s.createAlertRule)
	r.With(owner).Patch("/alerts/rules/{rule}", s.updateAlertRule)
	r.With(owner).Delete("/alerts/rules/{rule}", s.deleteAlertRule)
	r.Get("/alerts/incidents", s.listAlertIncidents)
	r.Get("/uptime/monitors", s.listMonitors)
	r.With(member).Post("/uptime/monitors", s.createMonitor)
	r.Get("/uptime/monitors/{monitor}", s.getMonitor)
	r.With(member).Patch("/uptime/monitors/{monitor}", s.updateMonitor)
	r.With(member).Delete("/uptime/monitors/{monitor}", s.deleteMonitor)
	r.Get("/services/{service}/uptime", s.serviceMonitors)
	r.With(member).Post("/services/{service}/uptime", s.monitorServiceDomain)
}

func (s *server) alertsReady(w http.ResponseWriter, r *http.Request) bool {
	if s.d.Alerts == nil {
		s.writeError(w, r, unavailable("alerts"))
		return false
	}
	return true
}

func (s *server) uptimeReady(w http.ResponseWriter, r *http.Request) bool {
	if s.d.Uptime == nil {
		s.writeError(w, r, unavailable("uptime monitors"))
		return false
	}
	return true
}

func (s *server) alertKinds(w http.ResponseWriter, r *http.Request) {
	if !s.alertsReady(w, r) {
		return
	}
	k, err := s.d.Alerts.Kinds(r.Context(), s.org(r).OrgID())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, items(k))
}

func (s *server) listAlertRules(w http.ResponseWriter, r *http.Request) {
	if !s.alertsReady(w, r) {
		return
	}
	rules, err := s.d.Alerts.Rules(r.Context(), s.org(r).OrgID())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, items(rules))
}

func ruleAuditMeta(rule *alerts.Rule) map[string]any {
	return map[string]any{"kind": rule.Kind, "project": rule.ProjectID, "service": rule.ServiceID, "environment": rule.EnvironmentID,
		"enabled": rule.Enabled, "threshold": rule.Threshold, "window_seconds": rule.WindowSeconds, "min_requests": rule.MinRequests,
		"repeat_seconds": rule.RepeatSeconds}
}

func (s *server) createAlertRule(w http.ResponseWriter, r *http.Request) {
	if !s.alertsReady(w, r) {
		return
	}
	var in alerts.RuleInput
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	os := s.org(r)
	rule, err := s.d.Alerts.CreateRule(r.Context(), os.OrgID(), in)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "alerts.rule_create", "alert_rule:"+rule.ID, ruleAuditMeta(rule))
	writeJSON(w, http.StatusCreated, rule)
}

func (s *server) updateAlertRule(w http.ResponseWriter, r *http.Request) {
	if !s.alertsReady(w, r) {
		return
	}
	var in alerts.RuleInput
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	os := s.org(r)
	rule, err := s.d.Alerts.UpdateRule(r.Context(), os.OrgID(), chi.URLParam(r, "rule"), in)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "alerts.rule_update", "alert_rule:"+rule.ID, ruleAuditMeta(rule))
	writeJSON(w, http.StatusOK, rule)
}

func (s *server) deleteAlertRule(w http.ResponseWriter, r *http.Request) {
	if !s.alertsReady(w, r) {
		return
	}
	os := s.org(r)
	rule, err := s.d.Alerts.DeleteRule(r.Context(), os.OrgID(), chi.URLParam(r, "rule"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "alerts.rule_delete", "alert_rule:"+rule.ID, ruleAuditMeta(rule))
	noContent(w)
}

func (s *server) listAlertIncidents(w http.ResponseWriter, r *http.Request) {
	if !s.alertsReady(w, r) {
		return
	}
	q := r.URL.Query()
	limit := 50
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 200 {
			s.writeError(w, r, invalid("limit", "limit must be from 1 to 200"))
			return
		}
		limit = n
	}
	// The cursor is "<started_at>~<id>"; a bare time (older clients) pages on the time only.
	var before time.Time
	var beforeID string
	if v := q.Get("before"); v != "" {
		at, id, _ := strings.Cut(v, "~")
		t, err := time.Parse(time.RFC3339Nano, at)
		if err != nil {
			s.writeError(w, r, invalid("before", "before must be the next cursor of the previous page"))
			return
		}
		before, beforeID = t, id
	}
	list, err := s.d.Alerts.Incidents(r.Context(), s.org(r).OrgID(), q.Get("state"), limit, before, beforeID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	out := items(list)
	if len(list) == limit {
		last := list[len(list)-1]
		out.Next = last.StartedAt.UTC().Format(time.RFC3339Nano) + "~" + last.ID
	}
	writeJSON(w, http.StatusOK, out)
}

// monitorAuditMeta names the monitor's host only: a URL's path or query may carry a token.
func monitorAuditMeta(name, raw string, enabled bool) map[string]any {
	host := ""
	if u, err := url.Parse(raw); err == nil {
		host = u.Host
	}
	return map[string]any{"name": name, "host": host, "enabled": enabled}
}

func (s *server) listMonitors(w http.ResponseWriter, r *http.Request) {
	if !s.uptimeReady(w, r) {
		return
	}
	list, err := s.d.Uptime.Monitors(r.Context(), s.org(r).OrgID())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, items(list))
}

func (s *server) getMonitor(w http.ResponseWriter, r *http.Request) {
	if !s.uptimeReady(w, r) {
		return
	}
	m, err := s.d.Uptime.Monitor(r.Context(), s.org(r).OrgID(), chi.URLParam(r, "monitor"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, m)
}

func (s *server) createMonitor(w http.ResponseWriter, r *http.Request) {
	if !s.uptimeReady(w, r) {
		return
	}
	var in uptime.Input
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	os := s.org(r)
	m, err := s.d.Uptime.Create(r.Context(), os.OrgID(), in, s.user(r).ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "uptime.monitor_create", "uptime_monitor:"+m.ID, monitorAuditMeta(m.Name, m.URL, m.Enabled))
	writeJSON(w, http.StatusCreated, m)
}

func (s *server) updateMonitor(w http.ResponseWriter, r *http.Request) {
	if !s.uptimeReady(w, r) {
		return
	}
	var in uptime.Input
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	os := s.org(r)
	m, err := s.d.Uptime.Update(r.Context(), os.OrgID(), chi.URLParam(r, "monitor"), in)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "uptime.monitor_update", "uptime_monitor:"+m.ID, monitorAuditMeta(m.Name, m.URL, m.Enabled))
	writeJSON(w, http.StatusOK, m)
}

func (s *server) deleteMonitor(w http.ResponseWriter, r *http.Request) {
	if !s.uptimeReady(w, r) {
		return
	}
	os := s.org(r)
	m, err := s.d.Uptime.Delete(r.Context(), os.OrgID(), chi.URLParam(r, "monitor"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "uptime.monitor_delete", "uptime_monitor:"+m.ID, monitorAuditMeta(m.Name, m.URL, m.Enabled))
	noContent(w)
}

func (s *server) serviceMonitors(w http.ResponseWriter, r *http.Request) {
	if !s.uptimeReady(w, r) {
		return
	}
	list, err := s.d.Uptime.ServiceMonitors(r.Context(), s.org(r).OrgID(), chi.URLParam(r, "service"), r.URL.Query().Get("environment"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, items(list))
}

func (s *server) monitorServiceDomain(w http.ResponseWriter, r *http.Request) {
	if !s.uptimeReady(w, r) {
		return
	}
	var in struct {
		DomainID string `json:"domain_id"`
	}
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	os := s.org(r)
	m, err := s.d.Uptime.MonitorDomain(r.Context(), os.OrgID(), chi.URLParam(r, "service"), in.DomainID, s.user(r).ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "uptime.monitor_create", "uptime_monitor:"+m.ID, monitorAuditMeta(m.Name, m.URL, m.Enabled))
	writeJSON(w, http.StatusCreated, m)
}
