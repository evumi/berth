package sqlite

import (
	"context"
	"strings"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// prunableStatuses are the terminal statuses whose logs retention may delete; `live` is
// terminal too but always keeps its logs (the overview shows the serving deployment's log).
const prunableStatuses = `('failed','rolled_back','superseded','cancelled')`

// notServing excludes a deployment that still has an instance in the routes: a partially rolled
// out deployment is `failed` but serves traffic, and its log explains why (§3).
const notServing = `NOT EXISTS (SELECT 1 FROM instances i WHERE i.org_id = deployments.org_id
	AND i.deployment_id = deployments.id AND i.state = 'healthy' AND i.weight > 0)`

// DeploymentPage lists newest first (created_at, then rowid) strictly after the cursor. Ties
// on created_at are broken by the cursor deployment's rowid; an id from another org (or none)
// matches no ties.
func (s *orgStore) DeploymentPage(ctx context.Context, serviceID string, f store.DeploymentFilter) ([]core.Deployment, error) {
	limit := f.Limit
	if limit <= 0 {
		limit = 50
	}
	q := `SELECT ` + deploymentCols + ` FROM deployments WHERE org_id = ? AND service_id = ?`
	args := []any{s.org, serviceID}
	if f.EnvironmentID != "" {
		q += ` AND environment_id = ?`
		args = append(args, f.EnvironmentID)
	}
	if len(f.Statuses) > 0 {
		q += ` AND status IN (?` + strings.Repeat(`,?`, len(f.Statuses)-1) + `)`
		for _, st := range f.Statuses {
			args = append(args, string(st))
		}
	}
	switch {
	case f.Before.At.IsZero():
	case f.Before.ID == "":
		q += ` AND created_at < ?`
		args = append(args, ts(f.Before.At))
	default:
		q += ` AND (created_at < ? OR (created_at = ? AND rowid < COALESCE((SELECT rowid FROM deployments WHERE org_id = ? AND id = ?), -1)))`
		args = append(args, ts(f.Before.At), ts(f.Before.At), s.org, f.Before.ID)
	}
	args = append(args, limit)
	rows, err := s.d.q.QueryContext(ctx, q+` ORDER BY created_at DESC, rowid DESC LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []core.Deployment{}
	for rows.Next() {
		d, err := scanDeployment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *d)
	}
	return out, rows.Err()
}

// PruneDeployLogs works in batches, one transaction each, so a large backlog never holds the
// write lock for long. Deleting a build_logs row returns its overflow pages to the freelist,
// which later writes reuse; the file does not shrink without VACUUM, but it stops growing.
func (s *orgStore) PruneDeployLogs(ctx context.Context, serviceID, environmentID string, r store.DeployLogRetention) (int, error) {
	batch := r.Batch
	if batch <= 0 {
		batch = 100
	}
	keep := max(r.Keep, 0)
	total := 0
	for {
		n := 0
		err := s.tx(ctx, func(t *orgStore) error {
			rows, err := t.d.q.QueryContext(ctx, `SELECT id FROM deployments
				WHERE org_id = ? AND service_id = ? AND environment_id = ? AND logs_pruned = 0 AND status IN `+prunableStatuses+`
				AND `+notServing+`
				AND (created_at < ? OR id NOT IN (SELECT id FROM deployments WHERE org_id = ? AND service_id = ? AND environment_id = ?
					ORDER BY created_at DESC, rowid DESC LIMIT ?))
				LIMIT ?`,
				t.org, serviceID, environmentID, ts(r.Since), t.org, serviceID, environmentID, keep, batch)
			if err != nil {
				return err
			}
			var ids []string
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					rows.Close()
					return err
				}
				ids = append(ids, id)
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return err
			}
			for _, id := range ids {
				if _, err := t.d.q.ExecContext(ctx, `DELETE FROM build_logs WHERE org_id = ? AND deployment_id = ?`, t.org, id); err != nil {
					return err
				}
				if _, err := t.d.q.ExecContext(ctx, `DELETE FROM deploy_events WHERE org_id = ? AND deployment_id = ?`, t.org, id); err != nil {
					return err
				}
				if _, err := t.d.q.ExecContext(ctx, `UPDATE deployments SET logs_pruned = 1 WHERE org_id = ? AND id = ?`, t.org, id); err != nil {
					return err
				}
			}
			n = len(ids)
			return nil
		})
		if err != nil {
			return total, err
		}
		total += n
		if n < batch || ctx.Err() != nil {
			return total, ctx.Err()
		}
	}
}

// DeployLogScopes lists the (org, service, environment) groups that have a deployment
// PruneDeployLogs would prune: prunable, not pruned yet, not serving, and too old or outside the
// newest Keep (ranked like PruneDeployLogs: created_at, then rowid). Filtering logs_pruned = 0
// first drives off the partial deployments_unpruned index so pruned history is never rescanned.
func (s *systemStore) DeployLogScopes(ctx context.Context, r store.DeployLogRetention) ([]store.DeployScope, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT DISTINCT deployments.org_id, deployments.service_id, deployments.environment_id
		FROM deployments
		WHERE deployments.logs_pruned = 0 AND deployments.status IN `+prunableStatuses+` AND `+notServing+`
		AND (deployments.created_at < ? OR deployments.id NOT IN (
			SELECT d2.id FROM deployments d2
			WHERE d2.org_id = deployments.org_id AND d2.service_id = deployments.service_id AND d2.environment_id = deployments.environment_id
			ORDER BY d2.created_at DESC, d2.rowid DESC LIMIT ?
		))
		ORDER BY deployments.org_id, deployments.service_id, deployments.environment_id`, ts(r.Since), max(r.Keep, 0))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.DeployScope
	for rows.Next() {
		var sc store.DeployScope
		if err := rows.Scan(&sc.OrgID, &sc.ServiceID, &sc.EnvironmentID); err != nil {
			return nil, err
		}
		out = append(out, sc)
	}
	return out, rows.Err()
}
