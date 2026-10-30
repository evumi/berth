package sqlite

import (
	"context"
	"fmt"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"sort"
	"strings"
)

func serviceDNSLabel(serviceID, orgSlug string) string {
	label := strings.ReplaceAll(serviceID, "_", "-")
	if strings.HasPrefix(serviceID, "svc_"+orgSlug+"_") && core.ValidServiceDNSLabel(label) {
		return label
	}
	label = "svc-" + orgSlug + "-" + ids.Random(6)
	if !core.ValidServiceDNSLabel(label) {
		// Very old organizations may have a slug that is not a valid DNS label.
		label = "svc-" + ids.Random(6) + "-" + ids.Random(6)
	}
	return label
}

// Backfill is a schema operation; every write is still qualified by the owning organization.
func (d *DB) backfillServiceDNS(ctx context.Context) error {
	rows, err := d.q.QueryContext(ctx, `SELECT s.org_id, s.id, o.slug FROM services s JOIN orgs o ON o.id=s.org_id WHERE s.dns_label = '' ORDER BY s.id`)
	if err != nil {
		return err
	}
	type identity struct{ org, id, slug string }
	var pending []identity
	for rows.Next() {
		var s identity
		if err := rows.Scan(&s.org, &s.id, &s.slug); err != nil {
			rows.Close()
			return err
		}
		pending = append(pending, s)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	// Reserve already-issued short service names before allocating names for legacy IDs.
	sort.SliceStable(pending, func(i, j int) bool {
		a := core.ValidServiceDNSLabel(strings.ReplaceAll(pending[i].id, "_", "-"))
		b := core.ValidServiceDNSLabel(strings.ReplaceAll(pending[j].id, "_", "-"))
		return a && !b
	})
	for _, s := range pending {
		assigned := false
		for attempt := 0; attempt < 32; attempt++ {
			id := s.id
			if attempt > 0 {
				id = ""
			}
			res, err := d.q.ExecContext(ctx, `UPDATE OR IGNORE services SET dns_label=? WHERE org_id=? AND id=? AND dns_label=''`, serviceDNSLabel(id, s.slug), s.org, s.id)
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
			return fmt.Errorf("allocate service DNS label: %w", core.ErrConflict)
		}
	}
	return nil
}
