package memstore

import (
	"context"

	"github.com/evumi/berth/internal/core"
)

func (o *orgStore) ServiceEdgeCache(ctx context.Context, id string) (*core.ServiceEdgeCache, error) {
	if _, err := o.Service(ctx, id); err != nil {
		return nil, err
	}
	o.s.mu.Lock()
	defer o.s.mu.Unlock()
	v := o.s.edgeCache[id]
	return &v, nil
}

func (o *orgStore) PutServiceEdgeCache(ctx context.Context, id string, v core.ServiceEdgeCache) error {
	if _, err := o.Service(ctx, id); err != nil {
		return err
	}
	o.s.mu.Lock()
	defer o.s.mu.Unlock()
	if o.s.edgeCache == nil {
		o.s.edgeCache = map[string]core.ServiceEdgeCache{}
	}
	o.s.edgeCache[id] = v
	return nil
}
