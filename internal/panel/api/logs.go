package api

import (
	"context"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// serviceEnv resolves the service and the ?environment= query (default: production).
func (s *server) serviceEnv(ctx context.Context, r *http.Request, os store.OrgStore) (*core.Service, *core.Environment, error) {
	svc, err := os.Service(ctx, chi.URLParam(r, "service"))
	if err != nil {
		return nil, nil, err
	}
	if id := r.URL.Query().Get("environment"); id != "" {
		env, err := s.envForService(ctx, os, svc, id)
		return svc, env, err
	}
	envs, err := os.Environments(ctx, svc.ProjectID)
	if err != nil {
		return nil, nil, err
	}
	for i := range envs {
		if envs[i].Kind == core.EnvProduction {
			return svc, &envs[i], nil
		}
	}
	return nil, nil, notFound("environment")
}

func (s *server) serviceLogs(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	svc, env, err := s.serviceEnv(ctx, r, os)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	tail, err := queryInt(r, "tail", 200, 0, 10000)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	opts := core.LogOptions{Tail: tail, Follow: r.URL.Query().Get("follow") != "0"}
	if v := r.URL.Query().Get("since"); v != "" {
		t, err := time.Parse(time.RFC3339Nano, v)
		if err != nil {
			s.writeError(w, r, invalid("since", "since must be an RFC 3339 time"))
			return
		}
		opts.Since = t
	}
	if id := r.URL.Query().Get("instance"); id != "" {
		ins, err := os.ServiceInstances(ctx, svc.ID, env.ID)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		ok := false
		for _, i := range ins {
			ok = ok || i.ID == id
		}
		if !ok {
			s.writeError(w, r, notFound("instance"))
			return
		}
		opts.InstanceID = id
	}
	if s.d.Logs == nil {
		s.writeError(w, r, unavailable("log streaming"))
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	lines, err := s.d.Logs.ServiceLogs(ctx, os.OrgID(), svc.ID, env.ID, opts)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	es, err := startSSE(w)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	pump(ctx, es, s.heartbeat, lines, func(l core.LogLine) (bool, error) { return false, es.send("log", l) })
}

type metricPoint struct {
	At         time.Time `json:"at"`
	CPUMilli   int       `json:"cpu_milli"`
	MemoryMB   int       `json:"memory_mb"`
	NetRxBytes int64     `json:"net_rx_bytes"`
	NetTxBytes int64     `json:"net_tx_bytes"`
}

type instanceMetrics struct {
	InstanceID string        `json:"instance_id"`
	Points     []metricPoint `json:"points"`
}

const (
	metricsRetention = 7 * 24 * time.Hour
	metricsLookback  = 10 * time.Minute
)

type idPoint struct {
	id string
	p  metricPoint
}

// netDeltas turns the stored network counters, which are cumulative per container (the latest
// Docker counter seen in each 1-minute bucket), into bytes transferred since the instance's
// previous point. The API contract is per-point deltas; a point without a predecessor, or
// after a counter reset (container restart), counts its whole value. Points must be ordered by
// time within each instance, as the store returns them.
func netDeltas(pts []store.MetricPoint) []idPoint {
	type last struct{ rx, tx int64 }
	prev := map[string]last{}
	out := make([]idPoint, 0, len(pts))
	for _, p := range pts {
		mp := metricPoint{At: p.At.UTC(), CPUMilli: p.CPUMilli, MemoryMB: p.MemoryMB, NetRxBytes: p.NetRxBytes, NetTxBytes: p.NetTxBytes}
		if l, ok := prev[p.InstanceID]; ok {
			if p.NetRxBytes >= l.rx {
				mp.NetRxBytes = p.NetRxBytes - l.rx
			}
			if p.NetTxBytes >= l.tx {
				mp.NetTxBytes = p.NetTxBytes - l.tx
			}
		}
		prev[p.InstanceID] = last{p.NetRxBytes, p.NetTxBytes}
		out = append(out, idPoint{p.InstanceID, mp})
	}
	return out
}

func (s *server) serviceMetrics(w http.ResponseWriter, r *http.Request) {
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
		if since, err = time.Parse(time.RFC3339Nano, v); err != nil {
			s.writeError(w, r, invalid("since", "since must be an RFC 3339 time"))
			return
		}
	}
	if since.Before(now.Add(-metricsRetention)) {
		since = now.Add(-metricsRetention)
	}
	ins, err := os.ServiceInstances(ctx, svc.ID, env.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	ids := make([]string, len(ins))
	out := make([]instanceMetrics, len(ins))
	idx := map[string]int{}
	for i, in := range ins {
		ids[i] = in.ID
		out[i] = instanceMetrics{InstanceID: in.ID, Points: []metricPoint{}}
		idx[in.ID] = i
	}
	// Fetch a little before since so the first returned point has a predecessor to diff with.
	pts, err := os.Metrics(ctx, ids, since.Add(-metricsLookback))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	for _, mp := range netDeltas(pts) {
		if i, ok := idx[mp.id]; ok && !mp.p.At.Before(since) {
			out[i].Points = append(out[i].Points, mp.p)
		}
	}
	writeJSON(w, http.StatusOK, items(out))
}
