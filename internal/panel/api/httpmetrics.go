package api

import (
	"net/http"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/panel/telemetry"
)

type httpMetricPoint struct {
	At       time.Time     `json:"at"`
	Requests int64         `json:"requests"`
	QPS      float64       `json:"qps"`
	PeakQPS  float64       `json:"peak_qps,omitempty"`
	Statuses map[int]int64 `json:"statuses"`
}
type httpMetricsResponse struct {
	Points            []httpMetricPoint `json:"points"`
	LastSample        *time.Time        `json:"last_sample"`
	Stale             bool              `json:"stale"`
	ResolutionSeconds int               `json:"resolution_seconds"`
	Tier              string            `json:"tier,omitempty"`
}

func (s *server) serviceHTTPMetrics(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	svc, env, err := s.serviceEnv(ctx, r, os)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	now := s.now()
	since := now.Add(-time.Hour)
	if v := r.URL.Query().Get("since"); v != "" {
		since, err = time.Parse(time.RFC3339Nano, v)
		if err != nil {
			s.writeError(w, r, invalid("since", "since must be an RFC 3339 time"))
			return
		}
	}
	var ts *telemetry.Store
	if s.d.Telemetry != nil {
		ts = s.d.Telemetry.TelemetryStore()
	}
	maxRetain := metricsRetention
	if ts != nil {
		maxRetain = time.Duration(core.TelemetryMaxRetentionDays) * 24 * time.Hour
	}
	if since.Before(now.Add(-maxRetain)) {
		since = now.Add(-maxRetain)
	}

	const metricsTierGrace = 5 * time.Minute
	// Long-window (>7d) queries use 1h (<=metrics_1h_days) or 1d (<=3y) rollups from telemetry.Store.
	if ts != nil && now.Sub(since) > metricsRetention+metricsTierGrace {
		org, oerr := os.Get(ctx)
		if oerr != nil {
			s.writeError(w, r, oerr)
			return
		}
		hot1hDays := core.TelemetryDefaultMetrics1hDays
		if cfg, cerr := s.d.Telemetry.Settings(ctx); cerr == nil && cfg.Metrics1hDays > 0 {
			hot1hDays = cfg.Metrics1hDays
		}
		var rollups []core.HTTPMetricRollupPoint
		resSec := 3600
		tier := "hot"
		if telemetry.ValidateOrgSlug(org.Slug) == nil {
			if now.Sub(since) > time.Duration(hot1hDays)*24*time.Hour+metricsTierGrace {
				resSec = 86400
				tier = "warm"
				rollups, err = ts.HTTPMetrics1d(ctx, os.OrgID(), org.Slug, svc.ID, env.ID, since, now)
			} else {
				rollups, err = ts.HTTPMetrics1h(ctx, os.OrgID(), org.Slug, svc.ID, env.ID, since, now)
				if err == nil && len(rollups) == 0 {
					resSec = 86400
					tier = "warm"
					rollups, err = ts.HTTPMetrics1d(ctx, os.OrgID(), org.Slug, svc.ID, env.ID, since, now)
				}
			}
			if err != nil {
				s.writeError(w, r, err)
				return
			}
		}
		out := httpMetricsResponse{Points: make([]httpMetricPoint, 0, len(rollups)), Stale: true, ResolutionSeconds: resSec, Tier: tier}
		for _, p := range rollups {
			st := p.Statuses
			if st == nil {
				st = map[int]int64{}
			}
			out.Points = append(out.Points, httpMetricPoint{
				At: p.At, Requests: p.Requests, QPS: p.AvgQPS, PeakQPS: p.PeakQPS, Statuses: st,
			})
			last := p.At
			out.LastSample = &last
		}
		if out.LastSample != nil {
			out.Stale = now.Sub(*out.LastSample) > time.Duration(resSec)*2*time.Second
		}
		writeJSON(w, http.StatusOK, out)
		return
	}

	resolution := time.Minute
	if now.Sub(since) > 6*time.Hour {
		resolution = 5 * time.Minute
	}
	if now.Sub(since) > 24*time.Hour {
		resolution = 15 * time.Minute
	}
	var ps []store.HTTPMetric
	if ts != nil {
		if org, oerr := os.Get(ctx); oerr == nil && telemetry.ValidateOrgSlug(org.Slug) == nil {
			ps, err = ts.HTTPMetrics1m(ctx, os.OrgID(), org.Slug, svc.ID, env.ID, since, resolution)
		}
		if err == nil && !s.d.Telemetry.IsMigrated() {
			if legacy, lerr := os.HTTPMetrics(ctx, svc.ID, env.ID, since, resolution); lerr == nil && len(legacy) > 0 && len(ps) == 0 {
				ps = legacy
			}
		}
	} else {
		ps, err = os.HTTPMetrics(ctx, svc.ID, env.ID, since, resolution)
	}
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	out := httpMetricsResponse{Points: []httpMetricPoint{}, Stale: true, ResolutionSeconds: int(resolution.Seconds()), Tier: "hot"}
	for _, p := range ps {
		if p.At.After(now) {
			continue
		}
		at := p.At.Truncate(resolution)
		if len(out.Points) == 0 || !out.Points[len(out.Points)-1].At.Equal(at) {
			out.Points = append(out.Points, httpMetricPoint{At: at, Statuses: map[int]int64{}})
		}
		a := &out.Points[len(out.Points)-1]
		a.QPS += p.QPS
		for code, count := range p.Statuses {
			a.Statuses[code] += count
			a.Requests += count
		}
		if out.LastSample == nil || p.LastSample.After(*out.LastSample) {
			last := p.LastSample
			out.LastSample = &last
		}
	}
	if out.LastSample != nil {
		out.Stale = now.Sub(*out.LastSample) > 2*time.Minute
	}
	writeJSON(w, http.StatusOK, out)
}
