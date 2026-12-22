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
	Incident(ctx context.Context, orgID, id string) (*alerts.Incident, error)
	AcknowledgeIncident(ctx context.Context, orgID, id string, by *core.User, seen time.Time) (*alerts.Incident, bool, error)
	Silences(ctx context.Context, orgID string) ([]alerts.SilenceView, error)
	Silence(ctx context.Context, orgID, id string) (*alerts.SilenceView, error)
	CreateSilence(ctx context.Context, orgID string, in alerts.SilenceInput, by string) (*alerts.SilenceView, error)
	UpdateSilence(ctx context.Context, orgID, id string, in alerts.SilenceInput) (*alerts.SilenceView, error)
	DeleteSilence(ctx context.Context, orgID, id string) (*store.AlertSilence, error)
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
	owner := s.mw.RequireRole(core.RoleOwner)
	r.Get("/alerts/kinds", s.alertKinds)
	r.Get("/alerts/rules", s.listAlertRules)
	r.With(owner).Post("/alerts/rules", s.createAlertRule)
	r.With(owner).Patch("/alerts/rules/{rule}", s.updateAlertRule)
	r.With(owner).Delete("/alerts/rules/{rule}", s.deleteAlertRule)
	r.Get("/alerts/incidents", s.listAlertIncidents)
	r.With(s.requireNonViewer).Post("/alerts/incidents/{incident}/acknowledge", s.acknowledgeAlertIncident)
	r.Get("/alert-silences", s.listAlertSilences)
	r.With(s.requireNonViewer).Post("/alert-silences", s.createAlertSilence)
	r.With(s.requireNonViewer).Patch("/alert-silences/{silence}", s.updateAlertSilence)
	r.With(s.requireNonViewer).Delete("/alert-silences/{silence}", s.deleteAlertSilence)
	r.Get("/uptime/monitors", s.listMonitors)
	r.With(s.requireNonViewer).Post("/uptime/monitors", s.createMonitor)
	r.Get("/uptime/monitors/{monitor}", s.getMonitor)
	r.With(s.requireNonViewer).Patch("/uptime/monitors/{monitor}", s.updateMonitor)
	r.With(s.requireNonViewer).Delete("/uptime/monitors/{monitor}", s.deleteMonitor)
	r.Get("/services/{service}/uptime", s.serviceMonitors)
	r.With(s.requireNonViewer).Post("/services/{service}/uptime", s.monitorServiceDomain)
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
	if s.isRestricted(r) {
		filtered := make([]alerts.Rule, 0, len(rules))
		for _, rule := range rules {
			if rule.ProjectID != "" && s.canSeeProject(r, rule.ProjectID) {
				filtered = append(filtered, rule)
			}
		}
		rules = filtered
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
	if !s.isRestricted(r) {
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
		return
	}
	// Restricted (selected_projects) members: scan raw pages until collecting limit authorized
	// incidents or DB exhaustion, deriving the next cursor from pre-filter raw rows so older
	// incidents in authorized projects remain reachable behind newer unauthorized ones.
	const maxFilterPages = 20
	state := q.Get("state")
	orgID := s.org(r).OrgID()
	list := make([]alerts.Incident, 0, limit)
	curBefore, curBeforeID := before, beforeID
	var lastRaw alerts.Incident
	var hasMore bool
	for page := 0; page < maxFilterPages && len(list) < limit; page++ {
		raw, err := s.d.Alerts.Incidents(r.Context(), orgID, state, limit, curBefore, curBeforeID)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		if len(raw) == 0 {
			hasMore = false
			break
		}
		for i, inc := range raw {
			lastRaw = inc
			if inc.ProjectID != "" && s.canSeeProject(r, inc.ProjectID) {
				list = append(list, inc)
				if len(list) == limit {
					hasMore = i < len(raw)-1 || len(raw) == limit
					break
				}
			}
		}
		if len(list) == limit {
			break
		}
		if len(raw) < limit {
			hasMore = false
			break
		}
		hasMore = true
		curBefore, curBeforeID = lastRaw.StartedAt, lastRaw.ID
	}
	out := items(list)
	if hasMore && lastRaw.ID != "" {
		out.Next = lastRaw.StartedAt.UTC().Format(time.RFC3339Nano) + "~" + lastRaw.ID
	}
	writeJSON(w, http.StatusOK, out)
}

// acknowledgeAlertIncident is for whoever may silence the same alert: it quiets one incident.
func (s *server) acknowledgeAlertIncident(w http.ResponseWriter, r *http.Request) {
	if !s.alertsReady(w, r) {
		return
	}
	os := s.org(r)
	id := chi.URLParam(r, "incident")
	cur, err := s.d.Alerts.Incident(r.Context(), os.OrgID(), id)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	// The list hides these from the caller, so they do not exist here either.
	if s.isRestricted(r) && (cur.ProjectID == "" || !s.canSeeProject(r, cur.ProjectID)) {
		s.writeError(w, r, notFound("alert incident"))
		return
	}
	if err := s.checkMonitorsOrSilences(r, cur.ProjectID); err != nil {
		s.writeError(w, r, err)
		return
	}
	var in struct {
		EvidenceAt *time.Time `json:"evidence_at"`
	}
	if err := decodeOptional(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	var seen time.Time
	if in.EvidenceAt != nil {
		// The store keeps nanoseconds since 1970: 0 would mean "none", and dates far off wrap.
		if y := in.EvidenceAt.UTC().Year(); y < 2000 || y > 2200 {
			s.writeError(w, r, invalid("evidence_at", "evidence_at must be the evidence_at of the incident"))
			return
		}
		seen = *in.EvidenceAt
	}
	inc, changed, err := s.d.Alerts.AcknowledgeIncident(r.Context(), os.OrgID(), id, s.user(r), seen)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if changed {
		s.audit(r, os, "alerts.incident_acknowledge", "alert_incident:"+inc.ID, map[string]any{
			"kind": inc.Kind, "target": inc.TargetName, "project": inc.ProjectID, "service": inc.ServiceID, "node": inc.NodeID,
			"observed": inc.Value, "threshold": inc.Threshold, // audit drops a "value" key
		})
	}
	writeJSON(w, http.StatusOK, inc)
}

// monitorAuditMeta names the monitor's host only: a URL's path or query may carry a token.
func monitorAuditMeta(name, raw string, enabled bool) map[string]any {
	host := ""
	if u, err := url.Parse(raw); err == nil {
		host = u.Host
	}
	return map[string]any{"name": name, "host": host, "enabled": enabled}
}

func (s *server) monitorProjectID(r *http.Request, serviceID string) (string, error) {
	if serviceID == "" {
		return "", nil
	}
	svc, err := s.org(r).Service(r.Context(), serviceID)
	if err != nil {
		return "", err
	}
	return svc.ProjectID, nil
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
	if s.isRestricted(r) {
		filtered := make([]uptime.Monitor, 0, len(list))
		for _, m := range list {
			if m.ServiceID != "" {
				if _, err := s.org(r).Service(r.Context(), m.ServiceID); err == nil {
					filtered = append(filtered, m)
				}
			}
		}
		list = filtered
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
	if s.isRestricted(r) {
		if m.ServiceID == "" {
			s.writeError(w, r, notFound("uptime monitor"))
			return
		}
		if _, err := s.org(r).Service(r.Context(), m.ServiceID); err != nil {
			s.writeError(w, r, notFound("uptime monitor"))
			return
		}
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
	svcID := ""
	if in.ServiceID != nil {
		svcID = *in.ServiceID
	}
	pid, err := s.monitorProjectID(r, svcID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.checkMonitorsOrSilences(r, pid); err != nil {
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
	os := s.org(r)
	cur, err := s.d.Uptime.Monitor(r.Context(), os.OrgID(), chi.URLParam(r, "monitor"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if s.isRestricted(r) && cur.ServiceID == "" {
		s.writeError(w, r, notFound("uptime monitor"))
		return
	}
	curPID, err := s.monitorProjectID(r, cur.ServiceID)
	if err != nil {
		s.writeError(w, r, notFound("uptime monitor"))
		return
	}
	if err := s.checkMonitorsOrSilences(r, curPID); err != nil {
		s.writeError(w, r, err)
		return
	}
	var in uptime.Input
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if in.ServiceID != nil {
		nextPID, err := s.monitorProjectID(r, *in.ServiceID)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		if err := s.checkMonitorsOrSilences(r, nextPID); err != nil {
			s.writeError(w, r, err)
			return
		}
	}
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
	cur, err := s.d.Uptime.Monitor(r.Context(), os.OrgID(), chi.URLParam(r, "monitor"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if s.isRestricted(r) && cur.ServiceID == "" {
		s.writeError(w, r, notFound("uptime monitor"))
		return
	}
	pid, err := s.monitorProjectID(r, cur.ServiceID)
	if err != nil {
		s.writeError(w, r, notFound("uptime monitor"))
		return
	}
	if err := s.checkMonitorsOrSilences(r, pid); err != nil {
		s.writeError(w, r, err)
		return
	}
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
	if _, err := s.org(r).Service(r.Context(), chi.URLParam(r, "service")); err != nil {
		s.writeError(w, r, err)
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
	svc, err := s.org(r).Service(r.Context(), chi.URLParam(r, "service"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.checkMonitorsOrSilences(r, svc.ProjectID); err != nil {
		s.writeError(w, r, err)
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
	m, err := s.d.Uptime.MonitorDomain(r.Context(), os.OrgID(), svc.ID, in.DomainID, s.user(r).ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "uptime.monitor_create", "uptime_monitor:"+m.ID, monitorAuditMeta(m.Name, m.URL, m.Enabled))
	writeJSON(w, http.StatusCreated, m)
}

func (s *server) silenceScopeProject(r *http.Request, projectID, serviceID, ruleID string) (string, error) {
	ctx := r.Context()
	os := s.org(r)
	var resolved string
	if serviceID != "" {
		svc, err := os.Service(ctx, serviceID)
		if err != nil {
			return "", err
		}
		if projectID != "" && projectID != svc.ProjectID {
			return "", notFound("service")
		}
		resolved = svc.ProjectID
	} else if projectID != "" {
		p, err := os.Project(ctx, projectID)
		if err != nil {
			return "", err
		}
		resolved = p.ID
	}
	if ruleID != "" {
		rule, err := os.AlertRule(ctx, ruleID)
		if err != nil {
			return "", err
		}
		rulePID := rule.ProjectID
		if rule.ServiceID != "" {
			svc, err := os.Service(ctx, rule.ServiceID)
			if err != nil {
				return "", notFound("alert rule")
			}
			rulePID = svc.ProjectID
		}
		if rulePID != "" && s.isRestricted(r) && !s.canSeeProject(r, rulePID) {
			return "", notFound("alert rule")
		}
		if resolved != "" && rulePID != "" && resolved != rulePID {
			return "", notFound("alert rule")
		}
		if resolved == "" {
			resolved = rulePID
		}
	}
	return resolved, nil
}

func (s *server) listAlertSilences(w http.ResponseWriter, r *http.Request) {
	if !s.alertsReady(w, r) {
		return
	}
	list, err := s.d.Alerts.Silences(r.Context(), s.org(r).OrgID())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if s.isRestricted(r) {
		filtered := make([]alerts.SilenceView, 0, len(list))
		for _, sil := range list {
			pid, err := s.silenceScopeProject(r, sil.ProjectID, sil.ServiceID, sil.RuleID)
			if err == nil && pid != "" && s.canSeeProject(r, pid) {
				filtered = append(filtered, sil)
			}
		}
		list = filtered
	}
	writeJSON(w, http.StatusOK, items(list))
}

func (s *server) createAlertSilence(w http.ResponseWriter, r *http.Request) {
	if !s.alertsReady(w, r) {
		return
	}
	var in alerts.SilenceInput
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	pid, err := s.silenceScopeProject(r, in.ProjectID, in.ServiceID, in.RuleID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.checkMonitorsOrSilences(r, pid); err != nil {
		s.writeError(w, r, err)
		return
	}
	os := s.org(r)
	sil, err := s.d.Alerts.CreateSilence(r.Context(), os.OrgID(), in, s.user(r).ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "alerts.silence_create", "alert_silence:"+sil.ID, map[string]any{
		"rule_id": sil.RuleID, "project_id": sil.ProjectID, "service_id": sil.ServiceID, "kind": sil.Kind, "ends_at": sil.EndsAt,
	})
	writeJSON(w, http.StatusCreated, sil)
}

func (s *server) updateAlertSilence(w http.ResponseWriter, r *http.Request) {
	if !s.alertsReady(w, r) {
		return
	}
	os := s.org(r)
	id := chi.URLParam(r, "silence")
	cur, err := s.d.Alerts.Silence(r.Context(), os.OrgID(), id)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	pid, err := s.silenceScopeProject(r, cur.ProjectID, cur.ServiceID, cur.RuleID)
	if err != nil || (s.isRestricted(r) && (pid == "" || !s.canSeeProject(r, pid))) {
		s.writeError(w, r, notFound("alert silence"))
		return
	}
	if err := s.checkMonitorsOrSilences(r, pid); err != nil {
		s.writeError(w, r, err)
		return
	}
	var in alerts.SilenceInput
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	sil, err := s.d.Alerts.UpdateSilence(r.Context(), os.OrgID(), id, in)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "alerts.silence_update", "alert_silence:"+sil.ID, map[string]any{"ends_at": sil.EndsAt})
	writeJSON(w, http.StatusOK, sil)
}

func (s *server) deleteAlertSilence(w http.ResponseWriter, r *http.Request) {
	if !s.alertsReady(w, r) {
		return
	}
	os := s.org(r)
	id := chi.URLParam(r, "silence")
	cur, err := s.d.Alerts.Silence(r.Context(), os.OrgID(), id)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	pid, err := s.silenceScopeProject(r, cur.ProjectID, cur.ServiceID, cur.RuleID)
	if err != nil || (s.isRestricted(r) && (pid == "" || !s.canSeeProject(r, pid))) {
		s.writeError(w, r, notFound("alert silence"))
		return
	}
	if err := s.checkMonitorsOrSilences(r, pid); err != nil {
		s.writeError(w, r, err)
		return
	}
	if _, err := s.d.Alerts.DeleteSilence(r.Context(), os.OrgID(), id); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "alerts.silence_delete", "alert_silence:"+id, nil)
	noContent(w)
}
