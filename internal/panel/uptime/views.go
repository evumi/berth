package uptime

import (
	"context"
	"net/url"
	"strings"
	"time"

	"github.com/evumi/berth/internal/panel/store"
)

// Monitor is the API view of a monitor with its recent history.
type Monitor struct {
	ID                  string     `json:"id"`
	Name                string     `json:"name"`
	URL                 string     `json:"url"`
	Method              string     `json:"method"`
	IntervalSeconds     int        `json:"interval_seconds"`
	TimeoutSeconds      int        `json:"timeout_seconds"`
	StatusMin           int        `json:"status_min"`
	StatusMax           int        `json:"status_max"`
	Keyword             string     `json:"keyword"`
	FailuresBeforeAlert int        `json:"failures_before_alert"`
	Enabled             bool       `json:"enabled"`
	ServiceID           string     `json:"service_id"`
	EnvironmentID       string     `json:"environment_id"`
	Status              string     `json:"status"` // pending | up | degraded | down | paused
	ConsecutiveFailures int        `json:"consecutive_failures"`
	LastCheckedAt       *time.Time `json:"last_checked_at"`
	LastStatusCode      int        `json:"last_status_code"`
	LastLatencyMS       int        `json:"last_latency_ms"`
	LastError           string     `json:"last_error"`
	// Uptime24h and Uptime7d are percentages of successful checks; nil without checks.
	Uptime24h       *float64 `json:"uptime_24h"`
	Uptime7d        *float64 `json:"uptime_7d"`
	AvgLatencyMS24h *int     `json:"avg_latency_ms_24h"`
	// Series is the last 24 hours in 30-minute buckets, oldest first.
	Series    []Point   `json:"series"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// MonitorDetail adds the newest checks, newest first.
type MonitorDetail struct {
	Monitor
	Checks []Check `json:"checks"`
}

// Point is one bucket of checks.
type Point struct {
	At           time.Time `json:"at"`
	Total        int       `json:"total"`
	OK           int       `json:"ok"`
	AvgLatencyMS int       `json:"avg_latency_ms"`
}

// Check is one probe result.
type Check struct {
	At         time.Time `json:"at"`
	OK         bool      `json:"ok"`
	StatusCode int       `json:"status_code"`
	LatencyMS  int       `json:"latency_ms"`
	ErrorClass string    `json:"error_class"`
}

const (
	seriesBucket = 30 * time.Minute
	recentChecks = 50
)

func (m *Manager) view(ctx context.Context, os store.OrgStore, mon store.UptimeMonitor) (*Monitor, error) {
	v := &Monitor{ID: mon.ID, Name: mon.Name, URL: mon.URL, Method: mon.Method, IntervalSeconds: mon.IntervalSeconds,
		TimeoutSeconds: mon.TimeoutSeconds, StatusMin: mon.StatusMin, StatusMax: mon.StatusMax, Keyword: mon.Keyword,
		FailuresBeforeAlert: mon.FailuresBeforeAlert, Enabled: mon.Enabled, ServiceID: mon.ServiceID, EnvironmentID: mon.EnvironmentID,
		Status: mon.Status, ConsecutiveFailures: mon.ConsecutiveFailures, LastStatusCode: mon.LastStatusCode,
		LastLatencyMS: mon.LastLatencyMS, LastError: mon.LastError, Series: []Point{}, CreatedAt: mon.CreatedAt, UpdatedAt: mon.UpdatedAt}
	if v.Status == "" {
		v.Status = "pending"
	}
	if !mon.Enabled {
		v.Status = "paused"
	}
	if !mon.LastCheckedAt.IsZero() {
		t := mon.LastCheckedAt
		v.LastCheckedAt = &t
	}
	now := m.now()
	day, err := os.UptimeBuckets(ctx, mon.ID, now.Add(-24*time.Hour), seriesBucket)
	if err != nil {
		return nil, err
	}
	var total, ok, latSum int
	for _, b := range day {
		v.Series = append(v.Series, Point{At: b.At, Total: b.Total, OK: b.OK, AvgLatencyMS: b.AvgLatencyMS})
		total, ok, latSum = total+b.Total, ok+b.OK, latSum+b.AvgLatencyMS*b.OK
	}
	if total > 0 {
		p := pct(ok, total)
		v.Uptime24h = &p
	}
	if ok > 0 {
		a := latSum / ok
		v.AvgLatencyMS24h = &a
	}
	week, err := os.UptimeBuckets(ctx, mon.ID, now.Add(-store.UptimeCheckRetention), 24*time.Hour)
	if err != nil {
		return nil, err
	}
	total, ok = 0, 0
	for _, b := range week {
		total, ok = total+b.Total, ok+b.OK
	}
	if total > 0 {
		p := pct(ok, total)
		v.Uptime7d = &p
	}
	return v, nil
}

// pct is ok/total as a percentage rounded down to two decimals, so 99.999 % never shows as 100.
func pct(ok, total int) float64 {
	return float64(ok*10000/total) / 100
}

// Monitors lists the org's monitors with their last 24 hours.
func (m *Manager) Monitors(ctx context.Context, orgID string) ([]Monitor, error) {
	os := m.cfg.Store.Org(orgID)
	list, err := os.UptimeMonitors(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Monitor, 0, len(list))
	for _, mon := range list {
		v, err := m.view(ctx, os, mon)
		if err != nil {
			return nil, err
		}
		out = append(out, *v)
	}
	return out, nil
}

// Monitor returns one monitor with its newest checks.
func (m *Manager) Monitor(ctx context.Context, orgID, id string) (*MonitorDetail, error) {
	os := m.cfg.Store.Org(orgID)
	mon, err := os.UptimeMonitor(ctx, id)
	if err != nil {
		return nil, err
	}
	v, err := m.view(ctx, os, *mon)
	if err != nil {
		return nil, err
	}
	checks, err := os.UptimeChecks(ctx, mon.ID, recentChecks)
	if err != nil {
		return nil, err
	}
	d := &MonitorDetail{Monitor: *v, Checks: []Check{}}
	for _, c := range checks {
		d.Checks = append(d.Checks, Check{At: c.At, OK: c.OK, StatusCode: c.StatusCode, LatencyMS: c.LatencyMS, ErrorClass: c.ErrorClass})
	}
	return d, nil
}

// ServiceMonitors lists the monitors that watch a service: linked to it, or pointing at one
// of its domains (in envID when set).
func (m *Manager) ServiceMonitors(ctx context.Context, orgID, serviceID, envID string) ([]Monitor, error) {
	os := m.cfg.Store.Org(orgID)
	svc, err := os.Service(ctx, serviceID)
	if err != nil {
		return nil, err
	}
	if envID != "" {
		env, err := os.Environment(ctx, envID)
		if err != nil {
			return nil, err
		}
		if env.ProjectID != svc.ProjectID {
			return nil, errNotFoundEnv(envID)
		}
	}
	domains, err := os.Domains(ctx, svc.ID, envID)
	if err != nil {
		return nil, err
	}
	hosts := map[string]bool{}
	for _, d := range domains {
		hosts[strings.ToLower(d.Hostname)] = true
	}
	list, err := os.UptimeMonitors(ctx)
	if err != nil {
		return nil, err
	}
	out := []Monitor{}
	for _, mon := range list {
		linked := mon.ServiceID == svc.ID && (envID == "" || mon.EnvironmentID == envID)
		if u, err := url.Parse(mon.URL); !linked && (err != nil || !hosts[strings.ToLower(u.Hostname())]) {
			continue
		}
		v, err := m.view(ctx, os, mon)
		if err != nil {
			return nil, err
		}
		out = append(out, *v)
	}
	return out, nil
}
