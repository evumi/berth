package memstore

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/evumi/berth/internal/core"
)

type edgeTrafficKey struct {
	orgID    string
	svcID    string
	envID    string
	hourUnix int64
}

func (y *system) PruneEdgeTraffic(_ context.Context, before time.Time) error {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	cutoff := before.UTC().Unix()
	for k := range s.edgeTraffic {
		if k.hourUnix < cutoff {
			delete(s.edgeTraffic, k)
		}
	}
	return nil
}

func (o *orgStore) MergeEdgeTraffic(ctx context.Context, buckets []core.EdgeTrafficBucket) error {
	for _, b := range buckets {
		if b.ServiceID == "" || b.EnvironmentID == "" || b.Hour.IsZero() {
			return core.ErrInvalid
		}
		if err := o.httpScope(ctx, b.ServiceID, b.EnvironmentID); err != nil {
			return err
		}
	}
	s := o.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.edgeTraffic == nil {
		s.edgeTraffic = map[edgeTrafficKey]core.EdgeTrafficBucket{}
	}
	for _, b := range buckets {
		hour := b.Hour.UTC().Truncate(time.Hour)
		k := edgeTrafficKey{orgID: o.org, svcID: b.ServiceID, envID: b.EnvironmentID, hourUnix: hour.Unix()}
		b.OrgID = o.org
		b.Hour = hour
		cur, ok := s.edgeTraffic[k]
		if !ok {
			cur = core.EdgeTrafficBucket{OrgID: o.org, ServiceID: b.ServiceID, EnvironmentID: b.EnvironmentID, Hour: hour}
		}
		s.edgeTraffic[k] = core.MergeEdgeTrafficBucket(cur, b)
	}
	return nil
}

func (o *orgStore) EdgeTraffic(ctx context.Context, serviceID, environmentID string, from, to time.Time) ([]core.EdgeTrafficBucket, error) {
	if err := o.httpScope(ctx, serviceID, environmentID); err != nil {
		return nil, err
	}
	s := o.s
	s.mu.Lock()
	defer s.mu.Unlock()
	fromU := from.UTC().Unix()
	toU := to.UTC().Unix()
	var out []core.EdgeTrafficBucket
	for k, b := range s.edgeTraffic {
		if k.orgID == o.org && k.svcID == serviceID && k.envID == environmentID && k.hourUnix >= fromU && k.hourUnix < toU {
			cp := b
			cp.VisitorHLL = append([]byte(nil), b.VisitorHLL...)
			cp.TopPages = append([]core.EdgeTrafficCount(nil), b.TopPages...)
			cp.BrokenLinks = append([]core.EdgeTrafficCount(nil), b.BrokenLinks...)
			cp.TopReferrers = append([]core.EdgeTrafficCount(nil), b.TopReferrers...)
			cp.StatusCodes = append([]core.EdgeTrafficCount(nil), b.StatusCodes...)
			cp.TopProbes = append([]core.EdgeTrafficCount(nil), b.TopProbes...)
			cp.TopAssets = append([]core.EdgeTrafficAsset(nil), b.TopAssets...)
			cp.IngressNodes = append([]string(nil), b.IngressNodes...)
			out = append(out, cp)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Hour.Before(out[j].Hour) })
	return out, nil
}

func (o *orgStore) EdgeRedirects(ctx context.Context, serviceID string) ([]core.EdgeRedirect, error) {
	if _, err := o.Service(ctx, serviceID); err != nil {
		return nil, err
	}
	s := o.s
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []core.EdgeRedirect
	for _, r := range s.edgeRedirects[o.org] {
		if r.ServiceID == serviceID {
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SourcePath < out[j].SourcePath })
	return out, nil
}

func (o *orgStore) UpsertEdgeRedirect(ctx context.Context, r *core.EdgeRedirect) error {
	if r == nil {
		return core.ErrInvalid
	}
	src, dst, code, err := core.NormalizeEdgeRedirect(r.SourcePath, r.TargetURL, r.StatusCode)
	if err != nil {
		return err
	}
	if _, err := o.Service(ctx, r.ServiceID); err != nil {
		return err
	}
	s := o.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.edgeRedirects == nil {
		s.edgeRedirects = map[string][]core.EdgeRedirect{}
	}
	now := r.UpdatedAt
	if now.IsZero() {
		now = time.Now().UTC()
	}
	list := s.edgeRedirects[o.org]
	var svcExisting []core.EdgeRedirect
	for _, cur := range list {
		if cur.ServiceID == r.ServiceID {
			svcExisting = append(svcExisting, cur)
		}
	}
	if err := core.CheckEdgeRedirectLoop(svcExisting, src, dst); err != nil {
		return err
	}
	count := len(svcExisting)
	for i := range list {
		if list[i].ServiceID != r.ServiceID {
			continue
		}
		if list[i].SourcePath == src {
			list[i].TargetURL = dst
			list[i].StatusCode = code
			list[i].UpdatedAt = now
			*r = list[i]
			s.edgeRedirects[o.org] = list
			return nil
		}
	}
	if count >= core.EdgeRedirectMaxPerService {
		return fmt.Errorf("a service may have at most %d edge redirects: %w", core.EdgeRedirectMaxPerService, core.ErrInvalid)
	}
	createdAt := r.CreatedAt
	if createdAt.IsZero() {
		createdAt = now
	}
	r.OrgID = o.org
	r.SourcePath = src
	r.TargetURL = dst
	r.StatusCode = code
	r.CreatedAt = createdAt
	r.UpdatedAt = now
	s.edgeRedirects[o.org] = append(list, *r)
	return nil
}

func (o *orgStore) DeleteEdgeRedirect(ctx context.Context, serviceID, id string) error {
	if _, err := o.Service(ctx, serviceID); err != nil {
		return err
	}
	s := o.s
	s.mu.Lock()
	defer s.mu.Unlock()
	list := s.edgeRedirects[o.org]
	for i := range list {
		if list[i].ServiceID == serviceID && list[i].ID == id {
			s.edgeRedirects[o.org] = append(list[:i], list[i+1:]...)
			return nil
		}
	}
	return core.ErrNotFound
}

func (o *orgStore) EdgeTrafficBatch(ctx context.Context, targets map[string]string, from, to time.Time) ([]core.EdgeTrafficBucket, error) {
	defer o.lock()()
	var out []core.EdgeTrafficBucket
	for k, b := range o.s.edgeTraffic {
		if k.orgID == o.org && targets[k.svcID] == k.envID && !b.Hour.Before(from) && b.Hour.Before(to) {
			b.VisitorHLL = append([]byte(nil), b.VisitorHLL...)
			out = append(out, b)
		}
	}
	return out, nil
}
