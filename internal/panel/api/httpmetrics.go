package api

import (
	"net/http"
	"time"
)

type httpMetricPoint struct {
	At       time.Time     `json:"at"`
	Requests int64         `json:"requests"`
	QPS      float64       `json:"qps"`
	Statuses map[int]int64 `json:"statuses"`
}
type httpMetricsResponse struct {
	Points            []httpMetricPoint `json:"points"`
	LastSample        *time.Time        `json:"last_sample"`
	Stale             bool              `json:"stale"`
	ResolutionSeconds int               `json:"resolution_seconds"`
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
	if since.Before(now.Add(-metricsRetention)) {
		since = now.Add(-metricsRetention)
	}
	resolution := time.Minute
	if now.Sub(since) > 6*time.Hour {
		resolution = 5 * time.Minute
	}
	if now.Sub(since) > 24*time.Hour {
		resolution = 15 * time.Minute
	}
	ps, err := os.HTTPMetrics(ctx, svc.ID, env.ID, since, resolution)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	out := httpMetricsResponse{Points: []httpMetricPoint{}, Stale: true, ResolutionSeconds: int(resolution.Seconds())}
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
