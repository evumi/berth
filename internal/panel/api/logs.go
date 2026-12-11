package api

import (
	"context"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/panel/telemetry"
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

type replicaPoint struct {
	At       time.Time `json:"at"`
	Replicas int       `json:"replicas"`
}

type serviceMetricsResp struct {
	Items             []instanceMetrics               `json:"items"`
	Next              string                          `json:"next"`
	Replicas          []replicaPoint                  `json:"replicas"`
	ScaleEvents       []core.ScaleEvent               `json:"scale_events"`
	ResolutionSeconds int                             `json:"resolution_seconds,omitempty"`
	Tier              string                          `json:"tier,omitempty"`
	Series            []core.ServiceMetricRollupPoint `json:"series,omitempty"`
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

	// Allow a 5-minute grace window on tier cutoffs so minute-rounded 7d / 90d UI queries stay on
	// their expected hot tier despite clock skew or network transit.
	const metricsTierGrace = 5 * time.Minute
	// Long-window (>7d) queries use pre-aggregated service-level 1h (<=metrics_1h_days) or 1d (<=3y) rollups.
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
		var series []core.ServiceMetricRollupPoint
		resSec := 3600
		tier := "hot"
		if telemetry.ValidateOrgSlug(org.Slug) == nil {
			if now.Sub(since) > time.Duration(hot1hDays)*24*time.Hour+metricsTierGrace {
				resSec = 86400
				tier = "warm"
				series, err = ts.ServiceMetrics1d(ctx, os.OrgID(), org.Slug, svc.ID, env.ID, since, now)
			} else {
				series, err = ts.ServiceMetrics1h(ctx, os.OrgID(), org.Slug, svc.ID, env.ID, since, now)
				if err == nil && len(series) == 0 {
					resSec = 86400
					tier = "warm"
					series, err = ts.ServiceMetrics1d(ctx, os.OrgID(), org.Slug, svc.ID, env.ID, since, now)
				}
			}
			if err != nil {
				s.writeError(w, r, err)
				return
			}
		}
		if series == nil {
			series = []core.ServiceMetricRollupPoint{}
		}
		// Synthesize a service-level item & replica series so older chart components render seamlessly.
		pts := make([]metricPoint, 0, len(series))
		reps := make([]replicaPoint, 0, len(series))
		for _, p := range series {
			pts = append(pts, metricPoint{
				At: p.At, CPUMilli: int(p.CPUMilliAvg), MemoryMB: int(p.MemoryMBAvg),
				NetRxBytes: p.NetRxBytes, NetTxBytes: p.NetTxBytes,
			})
			reps = append(reps, replicaPoint{At: p.At, Replicas: p.ReplicasMax})
		}
		items := []instanceMetrics{}
		if len(pts) > 0 {
			items = []instanceMetrics{{InstanceID: "service", Points: pts}}
		}
		writeJSON(w, http.StatusOK, serviceMetricsResp{
			Items:             items,
			Replicas:          reps,
			ScaleEvents:       []core.ScaleEvent{},
			ResolutionSeconds: resSec,
			Tier:              tier,
			Series:            series,
		})
		return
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
	var pts []store.MetricPoint
	if ts != nil {
		if org, oerr := os.Get(ctx); oerr == nil && telemetry.ValidateOrgSlug(org.Slug) == nil {
			pts, err = ts.ServiceMetrics1m(ctx, os.OrgID(), org.Slug, ids, since.Add(-metricsLookback))
		}
		if err == nil && !s.d.Telemetry.IsMigrated() {
			if legacy, lerr := os.Metrics(ctx, ids, since.Add(-metricsLookback)); lerr == nil && len(legacy) > 0 {
				pts = mergeLegacyMetricPoints(pts, legacy)
			}
		}
	} else {
		pts, err = os.Metrics(ctx, ids, since.Add(-metricsLookback))
	}
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	tsSet := map[int64]time.Time{}
	for _, mp := range netDeltas(pts) {
		if i, ok := idx[mp.id]; ok && !mp.p.At.Before(since) {
			out[i].Points = append(out[i].Points, mp.p)
			tsSet[mp.p.At.UnixNano()] = mp.p.At
		}
	}
	// Reconstruct aligned stepped replica series + scale event markers for the metrics window.
	allEvents, _ := os.ScaleEvents(ctx, svc.ID, 200)
	envEvents := make([]core.ScaleEvent, 0)
	windowEvents := make([]core.ScaleEvent, 0)
	for _, ev := range allEvents {
		if ev.EnvironmentID != env.ID {
			continue
		}
		envEvents = append(envEvents, ev)
		if !ev.At.Before(since) {
			windowEvents = append(windowEvents, ev)
		}
	}
	currentReplicas := 0
	for _, in := range ins {
		if in.State == core.InstanceHealthy && in.Weight > 0 {
			currentReplicas++
		}
	}
	if currentReplicas == 0 && svc.Replicas > 0 {
		currentReplicas = svc.Replicas
	}
	replicas := buildReplicaSeries(since, now, currentReplicas, envEvents, tsSet)
	writeJSON(w, http.StatusOK, serviceMetricsResp{
		Items:             out,
		Replicas:          replicas,
		ScaleEvents:       windowEvents,
		ResolutionSeconds: 60,
		Tier:              "hot",
	})
}

func mergeLegacyMetricPoints(primary, legacy []store.MetricPoint) []store.MetricPoint {
	type k struct {
		id string
		at int64
	}
	seen := make(map[k]bool, len(primary))
	for _, p := range primary {
		seen[k{p.InstanceID, p.At.UTC().UnixNano()}] = true
	}
	merged := append([]store.MetricPoint{}, primary...)
	for _, p := range legacy {
		if !seen[k{p.InstanceID, p.At.UTC().UnixNano()}] {
			merged = append(merged, p)
		}
	}
	return merged
}

// buildReplicaSeries walks backwards from currentReplicas at now through non-blocked scale events
// (newest first) to compute the exact replica count at every metric timestamp and scale boundary.
func buildReplicaSeries(since, now time.Time, current int, envEventsDesc []core.ScaleEvent, tsSet map[int64]time.Time) []replicaPoint {
	type change struct {
		at       time.Time
		from, to int
	}
	changes := make([]change, 0, len(envEventsDesc))
	for _, ev := range envEventsDesc {
		if ev.Blocked || ev.From == ev.To {
			continue
		}
		changes = append(changes, change{at: ev.At.UTC(), from: ev.From, to: ev.To})
	}
	// Walk backwards from now to find replica count at `since`.
	countAtSince := current
	windowChanges := make([]change, 0, len(changes))
	for _, ch := range changes {
		if ch.at.After(now) {
			continue
		}
		if !ch.at.Before(since) {
			countAtSince = ch.from
			windowChanges = append(windowChanges, ch)
		}
	}
	// Reverse windowChanges to chronological order.
	for i, j := 0, len(windowChanges)-1; i < j; i, j = i+1, j-1 {
		windowChanges[i], windowChanges[j] = windowChanges[j], windowChanges[i]
	}
	// Collect sorted unique sample instants across [since, now]: metric points + scale events + bounds.
	times := make([]time.Time, 0, len(tsSet)+len(windowChanges)+2)
	addTime := func(t time.Time) {
		u := t.UTC()
		if _, ok := tsSet[u.UnixNano()]; !ok {
			tsSet[u.UnixNano()] = u
		}
	}
	addTime(since)
	for _, ch := range windowChanges {
		addTime(ch.at)
	}
	addTime(now)
	for _, t := range tsSet {
		times = append(times, t)
	}
	// Simple insertion/selection or slices.SortFunc (time ascending).
	for i := 1; i < len(times); i++ {
		for j := i; j > 0 && times[j].Before(times[j-1]); j-- {
			times[j], times[j-1] = times[j-1], times[j]
		}
	}
	series := make([]replicaPoint, 0, len(times))
	cur := countAtSince
	ci := 0
	for _, t := range times {
		for ci < len(windowChanges) && !windowChanges[ci].at.After(t) {
			cur = windowChanges[ci].to
			ci++
		}
		series = append(series, replicaPoint{At: t, Replicas: cur})
	}
	return series
}
