package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func (s *systemStore) PlatformHTTPS(ctx context.Context) (*store.HTTPSConfig, error) {
	c := &store.HTTPSConfig{}
	var raw string
	var version int64
	err := s.d.q.QueryRowContext(ctx, `SELECT version,data FROM platform_https WHERE id=1`).Scan(&version, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return c, nil
	}
	if err != nil {
		return nil, err
	}
	if err = json.Unmarshal([]byte(raw), c); err != nil {
		return nil, err
	}
	c.OrgID, c.ProjectID, c.Version = "", "", version
	return c, nil
}
func (s *systemStore) PutPlatformHTTPS(ctx context.Context, c *store.HTTPSConfig) error {
	if c.OrgID != "" || c.ProjectID != "" {
		return core.ErrInvalid
	}
	raw, err := json.Marshal(c)
	if err != nil {
		return err
	}
	var res sql.Result
	if c.Version == 0 {
		res, err = s.d.q.ExecContext(ctx, `INSERT INTO platform_https(id,version,data) VALUES(1,1,?) ON CONFLICT(id) DO NOTHING`, string(raw))
	} else {
		res, err = s.d.q.ExecContext(ctx, `UPDATE platform_https SET version=version+1,data=? WHERE id=1 AND version=?`, string(raw), c.Version)
	}
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return core.ErrConflict
	}
	c.Version++
	return nil
}
