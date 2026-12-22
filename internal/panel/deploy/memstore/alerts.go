package memstore

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

// Alert tables (alerts.go of the real store), created on first use. No cascades.
type alertTables struct {
	rules     map[string]*store.AlertRule
	incidents map[string]*store.AlertIncident
	silences  map[string]*store.AlertSilence
	monitors  map[string]*store.UptimeMonitor
	checks    map[string][]store.UptimeCheck // monitor id -> checks, oldest first
}

func (o *orgStore) alertTables() *alertTables {
	t := &o.s.alerts
	if t.rules == nil {
		t.rules, t.incidents, t.silences = map[string]*store.AlertRule{}, map[string]*store.AlertIncident{}, map[string]*store.AlertSilence{}
		t.monitors, t.checks = map[string]*store.UptimeMonitor{}, map[string][]store.UptimeCheck{}
	}
	return t
}

// alertScope is the real store's scope check; the caller holds the lock.
func (o *orgStore) alertScope(projectID, serviceID, envID string) error {
	if serviceID != "" {
		sv, ok := o.s.services[serviceID]
		if !ok || sv.OrgID != o.org || (projectID != "" && projectID != sv.ProjectID) {
			return notFound("service", serviceID)
		}
		projectID = sv.ProjectID
	}
	if projectID != "" {
		if p, ok := o.s.projects[projectID]; !ok || p.OrgID != o.org {
			return notFound("project", projectID)
		}
	}
	if envID != "" {
		e, ok := o.s.envs[envID]
		if !ok || e.OrgID != o.org || projectID == "" || e.ProjectID != projectID {
			return notFound("environment", envID)
		}
	}
	return nil
}

func (o *orgStore) AlertRules(ctx context.Context) ([]store.AlertRule, error) {
	defer o.lock()()
	out := []store.AlertRule{}
	for _, r := range o.alertTables().rules {
		if r.OrgID == o.org {
			out = append(out, *r)
		}
	}
	sort.Slice(out, func(a, b int) bool {
		if out[a].Kind != out[b].Kind {
			return out[a].Kind < out[b].Kind
		}
		return out[a].ID < out[b].ID
	})
	return out, nil
}

func (o *orgStore) AlertRule(ctx context.Context, id string) (*store.AlertRule, error) {
	defer o.lock()()
	if r, ok := o.alertTables().rules[id]; ok && r.OrgID == o.org {
		return cp(r), nil
	}
	return nil, notFound("alert rule", id)
}

func (o *orgStore) insertRule(r *store.AlertRule, ignore bool) error {
	for _, x := range o.alertTables().rules {
		if x.OrgID == o.org && x.Kind == r.Kind && x.ProjectID == r.ProjectID && x.ServiceID == r.ServiceID && x.EnvironmentID == r.EnvironmentID {
			if ignore {
				return nil
			}
			return fmt.Errorf("alert rule: %w", core.ErrConflict)
		}
	}
	if r.ID == "" {
		r.ID = ids.New("alr")
	}
	if r.CreatedAt.IsZero() {
		r.CreatedAt = time.Now().UTC()
	}
	if r.UpdatedAt.IsZero() {
		r.UpdatedAt = r.CreatedAt
	}
	r.OrgID = o.org
	o.alertTables().rules[r.ID] = cp(r)
	return nil
}

func (o *orgStore) CreateAlertRule(ctx context.Context, r *store.AlertRule) error {
	defer o.lock()()
	if err := o.alertScope(r.ProjectID, r.ServiceID, r.EnvironmentID); err != nil {
		return err
	}
	return o.insertRule(r, false)
}

func (o *orgStore) UpdateAlertRule(ctx context.Context, r *store.AlertRule) error {
	defer o.lock()()
	x, ok := o.alertTables().rules[r.ID]
	if !ok || x.OrgID != o.org {
		return notFound("alert rule", r.ID)
	}
	if r.UpdatedAt.IsZero() {
		r.UpdatedAt = time.Now().UTC()
	}
	x.Enabled, x.Threshold, x.WindowSeconds, x.MinRequests, x.RepeatSeconds, x.UpdatedAt = r.Enabled, r.Threshold, r.WindowSeconds, r.MinRequests, r.RepeatSeconds, r.UpdatedAt
	return nil
}

func (o *orgStore) DeleteAlertRule(ctx context.Context, id string) error {
	defer o.lock()()
	if x, ok := o.alertTables().rules[id]; !ok || x.OrgID != o.org {
		return notFound("alert rule", id)
	}
	delete(o.alertTables().rules, id)
	return nil
}

func (o *orgStore) EnsureAlertRules(ctx context.Context, rules []store.AlertRule) error {
	defer o.lock()()
	if _, ok := o.s.orgs[o.org]; !ok {
		return notFound("org", o.org)
	}
	for i := range rules {
		r := rules[i]
		r.ID = ""
		if err := o.alertScope(r.ProjectID, r.ServiceID, r.EnvironmentID); err != nil {
			return err
		}
		if err := o.insertRule(&r, true); err != nil {
			return err
		}
	}
	return nil
}

func (o *orgStore) incidents(keep func(*store.AlertIncident) bool) []store.AlertIncident {
	out := []store.AlertIncident{}
	for _, i := range o.alertTables().incidents {
		if i.OrgID == o.org && keep(i) {
			out = append(out, *i)
		}
	}
	return out
}

func (o *orgStore) OpenAlertIncidents(ctx context.Context) ([]store.AlertIncident, error) {
	defer o.lock()()
	out := o.incidents(func(i *store.AlertIncident) bool { return i.State == store.IncidentFiring })
	sort.Slice(out, func(a, b int) bool { return out[a].StartedAt.Before(out[b].StartedAt) })
	return out, nil
}

func (o *orgStore) AlertIncidents(ctx context.Context, f store.AlertIncidentFilter) ([]store.AlertIncident, error) {
	defer o.lock()()
	out := o.incidents(func(i *store.AlertIncident) bool {
		older := f.Before.IsZero() || i.StartedAt.Before(f.Before) ||
			(f.BeforeID != "" && i.StartedAt.Equal(f.Before) && i.ID < f.BeforeID)
		return (f.State == "" || i.ViewState() == f.State) && older
	})
	sort.Slice(out, func(a, b int) bool {
		if !out[a].StartedAt.Equal(out[b].StartedAt) {
			return out[a].StartedAt.After(out[b].StartedAt)
		}
		return out[a].ID > out[b].ID
	})
	limit := f.Limit
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (o *orgStore) PutAlertIncident(ctx context.Context, i *store.AlertIncident) error {
	defer o.lock()()
	t := o.alertTables()
	if i.State != store.IncidentFiring && i.State != store.IncidentResolved {
		return fmt.Errorf("incident state %q: %w", i.State, core.ErrInvalid)
	}
	if i.ID == "" {
		i.ID = ids.New("inc")
	}
	if x, ok := t.incidents[i.ID]; ok && x.OrgID != o.org {
		return notFound("alert incident", i.ID)
	}
	if i.State == store.IncidentFiring {
		for _, x := range t.incidents {
			if x.ID != i.ID && x.OrgID == o.org && x.State == store.IncidentFiring && x.Kind == i.Kind && x.TargetKey == i.TargetKey {
				return fmt.Errorf("alert incident: %w", core.ErrConflict)
			}
		}
	}
	i.OrgID = o.org
	if x, ok := t.incidents[i.ID]; ok {
		ack := x.Ack
		if x.Ack.At.Equal(i.Ack.At) {
			ack.ReopenedAt, ack.Reopens = i.Ack.ReopenedAt, i.Ack.Reopens
		}
		i.Ack = ack
	}
	t.incidents[i.ID] = cp(i)
	return nil
}

func (o *orgStore) AlertIncident(ctx context.Context, id string) (*store.AlertIncident, error) {
	defer o.lock()()
	if i, ok := o.alertTables().incidents[id]; ok && i.OrgID == o.org {
		return cp(i), nil
	}
	return nil, notFound("alert incident", id)
}

func (o *orgStore) AcknowledgeAlertIncident(ctx context.Context, id string, ack store.AlertAck) (*store.AlertIncident, bool, error) {
	defer o.lock()()
	i, ok := o.alertTables().incidents[id]
	switch {
	case !ok || i.OrgID != o.org:
		return nil, false, notFound("alert incident", id)
	case i.Ack.InEffect():
		return cp(i), false, nil
	case i.State != store.IncidentFiring:
		return nil, false, fmt.Errorf("alert incident %s has ended: %w", id, core.ErrConflict)
	}
	i.Ack = store.NextAck(i, ack)
	return cp(i), true, nil
}

func (o *orgStore) monitor(id string) (*store.UptimeMonitor, error) {
	if m, ok := o.alertTables().monitors[id]; ok && m.OrgID == o.org {
		return m, nil
	}
	return nil, notFound("uptime monitor", id)
}

func (o *orgStore) UptimeMonitors(ctx context.Context) ([]store.UptimeMonitor, error) {
	defer o.lock()()
	out := []store.UptimeMonitor{}
	for _, m := range o.alertTables().monitors {
		if m.OrgID == o.org {
			out = append(out, *m)
		}
	}
	sort.Slice(out, func(a, b int) bool {
		return out[a].Name < out[b].Name || (out[a].Name == out[b].Name && out[a].ID < out[b].ID)
	})
	return out, nil
}

func (o *orgStore) UptimeMonitor(ctx context.Context, id string) (*store.UptimeMonitor, error) {
	defer o.lock()()
	m, err := o.monitor(id)
	if err != nil {
		return nil, err
	}
	return cp(m), nil
}

func (o *orgStore) monitorLink(m *store.UptimeMonitor) error {
	if m.ServiceID == "" && m.EnvironmentID == "" {
		return nil
	}
	if m.ServiceID == "" || m.EnvironmentID == "" {
		return fmt.Errorf("monitor link: %w", core.ErrInvalid)
	}
	return o.alertScope("", m.ServiceID, m.EnvironmentID)
}

func (o *orgStore) CreateUptimeMonitor(ctx context.Context, m *store.UptimeMonitor) error {
	defer o.lock()()
	if err := o.monitorLink(m); err != nil {
		return err
	}
	for _, x := range o.alertTables().monitors {
		if x.OrgID == o.org && x.URL == m.URL {
			return fmt.Errorf("uptime monitor: %w", core.ErrConflict)
		}
	}
	if m.ID == "" {
		m.ID = ids.New("upm")
	}
	if m.CreatedAt.IsZero() {
		m.CreatedAt = time.Now().UTC()
	}
	if m.UpdatedAt.IsZero() {
		m.UpdatedAt = m.CreatedAt
	}
	m.OrgID = o.org
	c := cp(m)
	c.Status, c.ConsecutiveFailures, c.LastCheckedAt, c.LastStatusCode, c.LastLatencyMS, c.LastError = "", 0, time.Time{}, 0, 0, ""
	o.alertTables().monitors[m.ID] = c
	return nil
}

func (o *orgStore) UpdateUptimeMonitor(ctx context.Context, m *store.UptimeMonitor) error {
	defer o.lock()()
	x, err := o.monitor(m.ID)
	if err != nil {
		return err
	}
	if err := o.monitorLink(m); err != nil {
		return err
	}
	for _, y := range o.alertTables().monitors {
		if y.OrgID == o.org && y.ID != m.ID && y.URL == m.URL {
			return fmt.Errorf("uptime monitor: %w", core.ErrConflict)
		}
	}
	if m.UpdatedAt.IsZero() {
		m.UpdatedAt = time.Now().UTC()
	}
	x.Name, x.URL, x.Method, x.IntervalSeconds, x.TimeoutSeconds = m.Name, m.URL, m.Method, m.IntervalSeconds, m.TimeoutSeconds
	x.StatusMin, x.StatusMax, x.Keyword, x.FailuresBeforeAlert, x.Enabled = m.StatusMin, m.StatusMax, m.Keyword, m.FailuresBeforeAlert, m.Enabled
	x.ServiceID, x.EnvironmentID, x.UpdatedAt = m.ServiceID, m.EnvironmentID, m.UpdatedAt
	return nil
}

func (o *orgStore) DeleteUptimeMonitor(ctx context.Context, id string) error {
	defer o.lock()()
	if _, err := o.monitor(id); err != nil {
		return err
	}
	delete(o.alertTables().monitors, id)
	delete(o.alertTables().checks, id)
	return nil
}

func (o *orgStore) RecordUptimeCheck(ctx context.Context, monitorID string, c store.UptimeCheck) error {
	defer o.lock()()
	m, err := o.monitor(monitorID)
	if err != nil {
		return err
	}
	o.alertTables().checks[monitorID] = append(o.alertTables().checks[monitorID], c)
	if c.OK {
		m.ConsecutiveFailures, m.Status = 0, "up"
	} else {
		m.ConsecutiveFailures++
		m.Status = "degraded"
		if m.ConsecutiveFailures >= max(m.FailuresBeforeAlert, 1) {
			m.Status = "down"
		}
	}
	m.LastCheckedAt, m.LastStatusCode, m.LastLatencyMS, m.LastError = c.At, c.StatusCode, c.LatencyMS, c.ErrorClass
	o.recordRollupLocked(monitorID, m.Status, c)
	return nil
}

func (o *orgStore) UptimeBuckets(ctx context.Context, monitorID string, since time.Time, bucket time.Duration) ([]store.UptimeBucket, error) {
	defer o.lock()()
	if _, err := o.monitor(monitorID); err != nil {
		return nil, err
	}
	if bucket < time.Minute {
		return nil, fmt.Errorf("bucket: %w", core.ErrInvalid)
	}
	var out []store.UptimeBucket
	sums := map[int64]int{}
	for _, c := range o.alertTables().checks[monitorID] {
		if c.At.Before(since) {
			continue
		}
		at := c.At.UnixNano() / int64(bucket) * int64(bucket)
		if len(out) == 0 || out[len(out)-1].At.UnixNano() != at {
			out = append(out, store.UptimeBucket{At: time.Unix(0, at).UTC()})
		}
		b := &out[len(out)-1]
		b.Total++
		if c.OK {
			b.OK++
			sums[at] += c.LatencyMS
			b.AvgLatencyMS = sums[at] / b.OK
		}
	}
	return out, nil
}

func (o *orgStore) UptimeChecks(ctx context.Context, monitorID string, limit int) ([]store.UptimeCheck, error) {
	defer o.lock()()
	if _, err := o.monitor(monitorID); err != nil {
		return nil, err
	}
	all := o.alertTables().checks[monitorID]
	out := []store.UptimeCheck{}
	for i := len(all) - 1; i >= 0 && len(out) < max(limit, 1); i-- {
		out = append(out, all[i])
	}
	return out, nil
}

func (y *system) EnabledUptimeMonitors(ctx context.Context) ([]store.UptimeMonitor, error) {
	o := &orgStore{s: y.st()}
	defer o.lock()()
	var out []store.UptimeMonitor
	for _, m := range o.alertTables().monitors {
		if m.Enabled {
			out = append(out, *m)
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].ID < out[b].ID })
	return out, nil
}

func (y *system) PruneAlertData(ctx context.Context, checksBefore, incidentsBefore time.Time) error {
	o := &orgStore{s: y.st()}
	defer o.lock()()
	t := o.alertTables()
	for id, cs := range t.checks {
		kept := cs[:0]
		for _, c := range cs {
			if !c.At.Before(checksBefore) {
				kept = append(kept, c)
			}
		}
		t.checks[id] = kept
	}
	for id, i := range t.incidents {
		if i.State == store.IncidentResolved && i.ResolvedAt.Before(incidentsBefore) {
			delete(t.incidents, id)
		}
	}
	return nil
}
