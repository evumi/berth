package sqlite

import (
	"context"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// StaticSites applies the caller's project allowlist before reading any service
// configuration. The query count is independent of both project and site count.
func (s *orgStore) StaticSites(ctx context.Context, projects []string) (store.StaticInventory, error) {
	var inv store.StaticInventory
	if len(projects) == 0 {
		return inv, nil
	}
	args := []any{s.org}
	for _, p := range projects {
		args = append(args, p)
	}
	in := " IN (" + placeholders(len(projects)) + ")"
	const static = "kind = 'static' AND platform = '' AND "
	var err error
	inv.Services, err = s.queryServices(ctx, `SELECT `+serviceSelect+` FROM services WHERE org_id = ? AND `+static+"project_id"+in+" ORDER BY created_at DESC, id", args...)
	if err != nil || len(inv.Services) == 0 {
		return inv, err
	}
	inv.Production, err = s.queryEnvs(ctx, `SELECT `+envCols+` FROM environments WHERE org_id = ? AND kind = 'production' AND status <> 'deleted' AND project_id`+in, args...)
	if err != nil {
		return inv, err
	}
	scope := "s.kind = 'static' AND s.platform = '' AND e.kind = 'production' AND s.project_id" + in
	inv.Latest, err = s.newestDeployments(ctx, scope, "", args...)
	if err != nil {
		return inv, err
	}
	inv.Live, err = s.newestDeployments(ctx, scope, " AND d.status = 'live'", args...)
	if err != nil {
		return inv, err
	}
	inv.Domains, err = queryDomains(ctx, s.d.q, `SELECT `+domainCols+` FROM domains WHERE org_id = ? AND service_id IN
		(SELECT id FROM services WHERE org_id = ? AND `+static+"project_id"+in+") ORDER BY created_at, id", append([]any{s.org}, args...)...)
	return inv, err
}

// EdgeTrafficBatch is the legacy/backfill read. Leave heavyweight top lists
// in the control database and read only the requested production pairs.
func (s *orgStore) EdgeTrafficBatch(ctx context.Context, targets map[string]string, from, to time.Time) ([]core.EdgeTrafficBucket, error) {
	if len(targets) == 0 {
		return nil, nil
	}
	args := []any{s.org, from.Unix(), to.Unix()}
	for svc := range targets {
		args = append(args, svc)
	}
	rows, err := s.d.q.QueryContext(ctx, `SELECT service_id,environment_id,hour_unix,requests,bytes,status_2xx,status_4xx,status_5xx,visitor_hll
	FROM edge_traffic_hourly WHERE org_id = ? AND hour_unix >= ? AND hour_unix < ? AND service_id IN (`+placeholders(len(targets))+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.EdgeTrafficBucket
	for rows.Next() {
		b := core.EdgeTrafficBucket{OrgID: s.org}
		var hour int64
		if err := rows.Scan(&b.ServiceID, &b.EnvironmentID, &hour, &b.Requests, &b.Bytes, &b.Status2xx, &b.Status4xx, &b.Status5xx, &b.VisitorHLL); err != nil {
			return nil, err
		}
		if targets[b.ServiceID] == b.EnvironmentID {
			b.Hour = time.Unix(hour, 0).UTC()
			out = append(out, b)
		}
	}
	return out, rows.Err()
}
