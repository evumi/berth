package sqlite

import (
	"context"
	"fmt"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
)

// Called inside the schema migration transaction; no identifier or dependent row changes.
func (d *DB) backfillEnvironmentDNS(ctx context.Context) error {
	rows, err := d.q.QueryContext(ctx, `SELECT org_id, id FROM environments WHERE dns_code = '' ORDER BY id`)
	if err != nil {
		return err
	}
	type identity struct{ org, id string }
	var pending []identity
	for rows.Next() {
		var e identity
		if err := rows.Scan(&e.org, &e.id); err != nil {
			rows.Close()
			return err
		}
		pending = append(pending, e)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, e := range pending {
		assigned := false
		for attempt := 0; attempt < 32; attempt++ {
			res, err := d.q.ExecContext(ctx, `UPDATE OR IGNORE environments SET dns_code = ? WHERE org_id = ? AND id = ? AND dns_code = ''`, ids.Random(6), e.org, e.id)
			if err != nil {
				return err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if n == 1 {
				assigned = true
				break
			}
		}
		if !assigned {
			return fmt.Errorf("allocate environment DNS code: %w", core.ErrConflict)
		}
	}
	return nil
}
