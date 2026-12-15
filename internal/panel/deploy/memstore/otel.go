package memstore

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

type otelDestRow struct {
	dest    core.OTelDestination
	headers store.SealedSecret
}

func cloneOTelDest(d core.OTelDestination) core.OTelDestination {
	d.Headers = slices.Clone(d.Headers)
	if d.Headers == nil {
		d.Headers = []core.OTelDestinationHeader{}
	}
	d.Signals = slices.Clone(d.Signals)
	if d.Signals == nil {
		d.Signals = []string{}
	}
	d.ProjectIDs = slices.Clone(d.ProjectIDs)
	if d.ProjectIDs == nil {
		d.ProjectIDs = []string{}
	}
	return d
}

func (o *orgStore) OTelDestinations(_ context.Context) ([]core.OTelDestination, error) {
	o.s.mu.Lock()
	defer o.s.mu.Unlock()
	out := []core.OTelDestination{}
	for _, r := range o.s.otelDests {
		if r.dest.OrgID == o.org {
			out = append(out, cloneOTelDest(r.dest))
		}
	}
	slices.SortFunc(out, func(a, b core.OTelDestination) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

func (o *orgStore) OTelDestination(_ context.Context, id string) (*core.OTelDestination, error) {
	o.s.mu.Lock()
	defer o.s.mu.Unlock()
	r, ok := o.s.otelDests[id]
	if !ok || r.dest.OrgID != o.org {
		return nil, core.ErrNotFound
	}
	cp := cloneOTelDest(r.dest)
	return &cp, nil
}

func (o *orgStore) OTelDestinationHeaders(_ context.Context, id string) (store.SealedSecret, error) {
	o.s.mu.Lock()
	defer o.s.mu.Unlock()
	r, ok := o.s.otelDests[id]
	if !ok || r.dest.OrgID != o.org {
		return store.SealedSecret{}, core.ErrNotFound
	}
	return store.SealedSecret{Cipher: slices.Clone(r.headers.Cipher), Nonce: slices.Clone(r.headers.Nonce)}, nil
}

func (o *orgStore) CreateOTelDestination(_ context.Context, d *core.OTelDestination, headers store.SealedSecret) error {
	o.s.mu.Lock()
	defer o.s.mu.Unlock()
	if o.s.otelDests == nil {
		o.s.otelDests = map[string]*otelDestRow{}
	}
	for _, r := range o.s.otelDests {
		if r.dest.OrgID == o.org && r.dest.Name == d.Name {
			return core.ErrConflict
		}
	}
	for _, pid := range d.ProjectIDs {
		if p, ok := o.s.projects[pid]; !ok || p.OrgID != o.org {
			return core.ErrNotFound
		}
	}
	if d.TargetType == core.OTelTargetService {
		if s, ok := o.s.services[d.TargetServiceID]; !ok || s.OrgID != o.org || s.Deleting {
			return core.ErrNotFound
		}
	}
	if d.CreatedAt.IsZero() {
		d.CreatedAt = time.Now().UTC()
	}
	d.OrgID, d.UpdatedAt = o.org, d.CreatedAt
	o.s.otelDests[d.ID] = &otelDestRow{
		dest:    cloneOTelDest(*d),
		headers: store.SealedSecret{Cipher: slices.Clone(headers.Cipher), Nonce: slices.Clone(headers.Nonce)},
	}
	return nil
}

func (o *orgStore) UpdateOTelDestination(_ context.Context, d *core.OTelDestination, headers *store.SealedSecret) error {
	o.s.mu.Lock()
	defer o.s.mu.Unlock()
	r, ok := o.s.otelDests[d.ID]
	if !ok || r.dest.OrgID != o.org {
		return core.ErrNotFound
	}
	for id, other := range o.s.otelDests {
		if id != d.ID && other.dest.OrgID == o.org && other.dest.Name == d.Name {
			return core.ErrConflict
		}
	}
	for _, pid := range d.ProjectIDs {
		if p, ok := o.s.projects[pid]; !ok || p.OrgID != o.org {
			return core.ErrNotFound
		}
	}
	if d.TargetType == core.OTelTargetService {
		if s, ok := o.s.services[d.TargetServiceID]; !ok || s.OrgID != o.org || s.Deleting {
			return core.ErrNotFound
		}
	}
	d.OrgID, d.CreatedAt, d.UpdatedAt = o.org, r.dest.CreatedAt, time.Now().UTC()
	next := cloneOTelDest(*d)
	next.LastSuccessAt, next.LastErrorAt, next.LastErrorClass = r.dest.LastSuccessAt, r.dest.LastErrorAt, r.dest.LastErrorClass
	if headers == nil {
		next.Headers = r.dest.Headers
	} else {
		r.headers = store.SealedSecret{Cipher: slices.Clone(headers.Cipher), Nonce: slices.Clone(headers.Nonce)}
	}
	r.dest = next
	return nil
}

func (o *orgStore) DeleteOTelDestination(_ context.Context, id string) error {
	o.s.mu.Lock()
	defer o.s.mu.Unlock()
	r, ok := o.s.otelDests[id]
	if !ok || r.dest.OrgID != o.org {
		return core.ErrNotFound
	}
	delete(o.s.otelDests, id)
	return nil
}

func (o *orgStore) PutOTelDestinationDelivery(_ context.Context, id string, lastSuccess, lastError time.Time, errorClass string) error {
	o.s.mu.Lock()
	defer o.s.mu.Unlock()
	if r, ok := o.s.otelDests[id]; ok && r.dest.OrgID == o.org {
		if !lastSuccess.IsZero() {
			r.dest.LastSuccessAt = lastSuccess
		}
		if !lastError.IsZero() {
			r.dest.LastErrorAt = lastError
		}
		r.dest.LastErrorClass = errorClass
	}
	return nil
}

func (y *system) AllOTelDestinations(_ context.Context) ([]core.OTelDestination, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []core.OTelDestination{}
	for _, r := range s.otelDests {
		out = append(out, cloneOTelDest(r.dest))
	}
	slices.SortFunc(out, func(a, b core.OTelDestination) int {
		if a.OrgID != b.OrgID {
			return strings.Compare(a.OrgID, b.OrgID)
		}
		return strings.Compare(a.Name, b.Name)
	})
	return out, nil
}

func (o *orgStore) OTelSentryKey(_ context.Context, serviceID, envID string) (*core.OTelSentryKey, error) {
	o.s.mu.Lock()
	defer o.s.mu.Unlock()
	for _, k := range o.s.otelSentryKeys {
		if k.OrgID == o.org && k.ServiceID == serviceID && k.EnvironmentID == envID {
			cp := *k
			return &cp, nil
		}
	}
	return nil, core.ErrNotFound
}

func (o *orgStore) UpsertOTelSentryKey(_ context.Context, k *core.OTelSentryKey) error {
	if k == nil || k.ServiceID == "" || k.EnvironmentID == "" || len(k.PublicKey) < 16 {
		return core.ErrInvalid
	}
	o.s.mu.Lock()
	defer o.s.mu.Unlock()
	svc, ok := o.s.services[k.ServiceID]
	if !ok || svc.OrgID != o.org || svc.Deleting {
		return core.ErrNotFound
	}
	env, ok := o.s.envs[k.EnvironmentID]
	if !ok || env.OrgID != o.org || env.ProjectID != svc.ProjectID || env.Status == core.EnvDeleted {
		return core.ErrNotFound
	}
	if o.s.otelSentryKeys == nil {
		o.s.otelSentryKeys = map[int64]*core.OTelSentryKey{}
	}
	if k.CreatedAt.IsZero() {
		k.CreatedAt = time.Now().UTC()
	}
	k.OrgID = o.org
	k.ProjectID = svc.ProjectID
	for _, cur := range o.s.otelSentryKeys {
		if cur.OrgID == o.org && cur.ServiceID == k.ServiceID && cur.EnvironmentID == k.EnvironmentID {
			k.ProjectNum = cur.ProjectNum
			cp := *k
			o.s.otelSentryKeys[cur.ProjectNum] = &cp
			return nil
		}
	}
	if k.ProjectNum <= 0 {
		var maxNum int64 = 100000
		for num := range o.s.otelSentryKeys {
			if num >= maxNum {
				maxNum = num + 1
			}
		}
		k.ProjectNum = maxNum
	} else if _, exists := o.s.otelSentryKeys[k.ProjectNum]; exists {
		return core.ErrConflict
	}
	cp := *k
	o.s.otelSentryKeys[k.ProjectNum] = &cp
	return nil
}

func (o *orgStore) DeleteOTelSentryKey(_ context.Context, serviceID, envID string) error {
	o.s.mu.Lock()
	defer o.s.mu.Unlock()
	for num, k := range o.s.otelSentryKeys {
		if k.OrgID == o.org && k.ServiceID == serviceID && k.EnvironmentID == envID {
			delete(o.s.otelSentryKeys, num)
			return nil
		}
	}
	return core.ErrNotFound
}

func (y *system) OTelSentryKeyByProjectNum(_ context.Context, projectNum int64) (*core.OTelSentryKey, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	k, ok := s.otelSentryKeys[projectNum]
	if !ok {
		return nil, core.ErrNotFound
	}
	cp := *k
	return &cp, nil
}
