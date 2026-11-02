package memstore

import (
	"context"

	"github.com/evumi/berth/internal/core"
)

func (o *orgStore) ServiceGeoRouting(ctx context.Context, id string) (*core.ServiceGeoRouting, error) {
	if _, err := o.Service(ctx, id); err != nil {
		return nil, err
	}
	o.s.mu.Lock()
	defer o.s.mu.Unlock()
	v := o.s.geoSettings[id]
	return &v, nil
}
func (o *orgStore) PutServiceGeoRouting(ctx context.Context, id string, v core.ServiceGeoRouting) error {
	if _, err := o.Service(ctx, id); err != nil {
		return err
	}
	o.s.mu.Lock()
	defer o.s.mu.Unlock()
	if o.s.geoSettings == nil {
		o.s.geoSettings = map[string]core.ServiceGeoRouting{}
	}
	o.s.geoSettings[id] = v
	return nil
}
