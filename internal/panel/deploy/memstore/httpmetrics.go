package memstore

import (
	"context"
	"maps"
	"sort"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func (o *orgStore) httpScope(ctx context.Context, serviceID, envID string) error {
	s, err := o.Service(ctx, serviceID)
	if err != nil {
		return err
	}
	e, err := o.Environment(ctx, envID)
	if err != nil {
		return err
	}
	if s.ProjectID != e.ProjectID {
		return core.ErrNotFound
	}
	return nil
}
func (o *orgStore) PutHTTPMetrics(ctx context.Context, ps []store.HTTPMetric) error {
	for _, p := range ps {
		if err := o.httpScope(ctx, p.ServiceID, p.EnvironmentID); err != nil {
			return err
		}
	}
	s := o.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.httpMetrics == nil {
		s.httpMetrics = map[string][]store.HTTPMetric{}
	}
	for _, p := range ps {
		p.Statuses = maps.Clone(p.Statuses)
		found := false
		for i, old := range s.httpMetrics[o.org] {
			if old.ServiceID == p.ServiceID && old.EnvironmentID == p.EnvironmentID && old.NodeID == p.NodeID && old.Router == p.Router && old.At.Equal(p.At) {
				s.httpMetrics[o.org][i] = p
				found = true
				break
			}
		}
		if !found {
			s.httpMetrics[o.org] = append(s.httpMetrics[o.org], p)
		}
	}
	return nil
}
func (o *orgStore) HTTPMetrics(ctx context.Context, serviceID, envID string, since time.Time, resolution time.Duration) ([]store.HTTPMetric, error) {
	if err := o.httpScope(ctx, serviceID, envID); err != nil {
		return nil, err
	}
	s := o.s
	s.mu.Lock()
	defer s.mu.Unlock()
	by := map[int64]*store.HTTPMetric{}
	for _, p := range s.httpMetrics[o.org] {
		if p.ServiceID != serviceID || p.EnvironmentID != envID || p.At.Before(since) {
			continue
		}
		k := p.At.Unix()
		a := by[k]
		if a == nil {
			a = &store.HTTPMetric{At: p.At, Statuses: map[int]int64{}}
			by[k] = a
		}
		for code, count := range p.Statuses {
			a.Statuses[code] += count
			if p.Seconds > 0 {
				a.QPS += float64(count) / p.Seconds
			}
		}
		if p.LastSample.After(a.LastSample) {
			a.LastSample = p.LastSample
		}
	}

	buckets := map[int64]*store.HTTPMetric{}
	samples := map[int64]int{}
	for _, p := range by {
		at := p.At.Truncate(resolution)
		k := at.Unix()
		a := buckets[k]
		if a == nil {
			a = &store.HTTPMetric{At: at, Statuses: map[int]int64{}}
			buckets[k] = a
		}
		a.QPS += p.QPS
		samples[k]++
		if p.LastSample.After(a.LastSample) {
			a.LastSample = p.LastSample
		}
		for code, count := range p.Statuses {
			a.Statuses[code] += count
		}
	}
	for k, p := range buckets {
		p.QPS /= float64(samples[k])
	}
	by = buckets
	out := make([]store.HTTPMetric, 0, len(by))
	for _, p := range by {
		out = append(out, *p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].At.Before(out[j].At) })
	return out, nil
}
