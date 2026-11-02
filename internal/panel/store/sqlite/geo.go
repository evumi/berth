package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/evumi/berth/internal/core"
)

func (s *orgStore) ServiceGeoRouting(ctx context.Context, id string) (*core.ServiceGeoRouting, error) {
	if _, err := s.Service(ctx, id); err != nil {
		return nil, err
	}
	var out core.ServiceGeoRouting
	var b []byte
	err := s.d.q.QueryRowContext(ctx, `SELECT settings FROM service_geo_routing WHERE org_id=? AND service_id=?`, s.org, id).Scan(&b)
	if errors.Is(err, sql.ErrNoRows) {
		return &out, nil
	}
	if err != nil {
		return nil, err
	}
	err = json.Unmarshal(b, &out)
	return &out, err
}
func (s *orgStore) PutServiceGeoRouting(ctx context.Context, id string, v core.ServiceGeoRouting) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return s.tx(ctx, func(t *orgStore) error {
		if _, err := t.Service(ctx, id); err != nil {
			return err
		}
		_, err := t.d.q.ExecContext(ctx, `INSERT INTO service_geo_routing(service_id,org_id,settings) VALUES(?,?,?) ON CONFLICT(service_id) DO UPDATE SET settings=excluded.settings WHERE service_geo_routing.org_id=excluded.org_id`, id, t.org, b)
		return mapErr(err, "geo routing")
	})
}
