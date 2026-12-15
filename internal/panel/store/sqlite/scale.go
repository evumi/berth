package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
)

// ---------- in-place scaling and autoscaling ----------

func (s *orgStore) SetServiceReplicas(ctx context.Context, serviceID string, replicas int) error {
	res, err := s.d.q.ExecContext(ctx, `UPDATE services SET replicas = ? WHERE org_id = ? AND id = ?`, replicas, s.org, serviceID)
	return affected(res, err, "service")
}

func (s *orgStore) ReassignInstances(ctx context.Context, instanceIDs []string, deploymentID string) error {
	return s.tx(ctx, func(t *orgStore) error {
		d, err := t.Deployment(ctx, deploymentID)
		if err != nil {
			return err
		}
		for _, id := range instanceIDs {
			i, err := t.Instance(ctx, id)
			if err != nil {
				return err
			}
			if i.ServiceID != d.ServiceID || i.EnvironmentID != d.EnvironmentID {
				return fmt.Errorf("instance %s belongs to another service or environment: %w", id, core.ErrConflict)
			}
			res, err := t.d.q.ExecContext(ctx, `UPDATE instances SET deployment_id = ? WHERE org_id = ? AND id = ?`, deploymentID, t.org, id)
			if err := affected(res, err, "instance"); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *orgStore) AddScaleEvent(ctx context.Context, e *core.ScaleEvent) error {
	if e.ID == "" {
		e.ID = ids.New("scl")
	}
	if e.At.IsZero() {
		e.At = now()
	}
	e.OrgID = s.org
	return s.tx(ctx, func(t *orgStore) error {
		// The service and environment are this org's and belong together.
		if _, _, err := t.svcEnv(ctx, e.ServiceID, e.EnvironmentID); err != nil {
			return err
		}
		_, err := t.d.q.ExecContext(ctx, `INSERT INTO scale_events(id, org_id, service_id, environment_id, deployment_id, from_replicas,
			to_replicas, actor, reason, blocked, at) VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
			e.ID, t.org, e.ServiceID, e.EnvironmentID, e.DeploymentID, e.From, e.To, e.Actor, e.Reason, b2i(e.Blocked), ts(e.At))
		return mapErr(err, "scale event")
	})
}

func (s *orgStore) ScaleEvents(ctx context.Context, serviceID string, limit int) ([]core.ScaleEvent, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.d.q.QueryContext(ctx, `SELECT id, org_id, service_id, environment_id, deployment_id, from_replicas, to_replicas, actor,
		reason, blocked, at FROM scale_events WHERE org_id = ? AND service_id = ? ORDER BY at DESC, rowid DESC LIMIT ?`, s.org, serviceID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []core.ScaleEvent{}
	for rows.Next() {
		var e core.ScaleEvent
		var blocked int
		var at int64
		if err := rows.Scan(&e.ID, &e.OrgID, &e.ServiceID, &e.EnvironmentID, &e.DeploymentID, &e.From, &e.To, &e.Actor, &e.Reason, &blocked, &at); err != nil {
			return nil, err
		}
		e.Blocked, e.At = blocked != 0, fromTS(at)
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *systemStore) AutoscaledServices(ctx context.Context) ([]core.Service, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+serviceSelect+` FROM services WHERE autoscale <> '' AND deleting_at = 0 AND paused_at = 0 ORDER BY org_id, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.Service
	for rows.Next() {
		v, err := scanService(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *v)
	}
	return out, rows.Err()
}

func (s *systemStore) ScaleToZeroServices(ctx context.Context) ([]core.Service, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+serviceSelect+` FROM services WHERE (scale_to_zero <> '' OR sleeping_at <> 0) AND deleting_at = 0 AND paused_at = 0 ORDER BY org_id, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.Service
	for rows.Next() {
		v, err := scanService(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *v)
	}
	return out, rows.Err()
}

func (s *systemStore) PruneScaleEvents(ctx context.Context, before time.Time) error {
	_, err := s.d.q.ExecContext(ctx, `DELETE FROM scale_events WHERE at < ?`, ts(before))
	return err
}

// ---------- release controls ----------

func (s *orgStore) ReleasePolicy(ctx context.Context, projectID string) (*core.ReleasePolicy, error) {
	var raw, by string
	var at int64
	err := s.d.q.QueryRowContext(ctx, `SELECT policy, updated_by, updated_at FROM release_policies WHERE org_id = ? AND project_id = ?`,
		s.org, projectID).Scan(&raw, &by, &at)
	if err != nil {
		return nil, mapErr(err, "release policy")
	}
	var p core.ReleasePolicy
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return nil, fmt.Errorf("release policy: decode: %w", err)
	}
	p.OrgID, p.ProjectID, p.UpdatedBy, p.UpdatedAt = s.org, projectID, by, fromTS(at)
	p.Defaults()
	return &p, nil
}

func (s *orgStore) PutReleasePolicy(ctx context.Context, p *core.ReleasePolicy) error {
	if p.UpdatedAt.IsZero() {
		p.UpdatedAt = now()
	}
	p.OrgID = s.org
	return s.tx(ctx, func(t *orgStore) error {
		if p.ProjectID != "" {
			if _, err := t.Project(ctx, p.ProjectID); err != nil {
				return err
			}
		} else if _, err := t.Get(ctx); err != nil {
			return err
		}
		_, err := t.d.q.ExecContext(ctx, `INSERT INTO release_policies(org_id, project_id, policy, updated_by, updated_at) VALUES (?,?,?,?,?)
			ON CONFLICT(org_id, project_id) DO UPDATE SET policy = excluded.policy, updated_by = excluded.updated_by, updated_at = excluded.updated_at`,
			t.org, p.ProjectID, jsonCol(p), p.UpdatedBy, ts(p.UpdatedAt))
		return mapErr(err, "release policy")
	})
}

func (s *orgStore) DeleteReleasePolicy(ctx context.Context, projectID string) error {
	res, err := s.d.q.ExecContext(ctx, `DELETE FROM release_policies WHERE org_id = ? AND project_id = ?`, s.org, projectID)
	return affected(res, err, "release policy")
}

func (s *orgStore) SetDeploymentAwaiting(ctx context.Context, id string, since time.Time) error {
	return s.tx(ctx, func(t *orgStore) error {
		if _, err := t.Deployment(ctx, id); err != nil {
			return err
		}
		var (
			res sql.Result
			err error
		)
		if since.IsZero() {
			res, err = t.d.q.ExecContext(ctx, `UPDATE deployments SET awaiting_since = 0 WHERE org_id = ? AND id = ? AND status = 'queued' AND awaiting_since <> 0`,
				t.org, id)
		} else {
			res, err = t.d.q.ExecContext(ctx, `UPDATE deployments SET awaiting_since = ? WHERE org_id = ? AND id = ? AND status = 'queued'`,
				ts(since), t.org, id)
		}
		if err != nil {
			return mapErr(err, "deployment")
		}
		if n, _ := res.RowsAffected(); n == 0 {
			if since.IsZero() {
				return fmt.Errorf("deployment %s is not awaiting approval: %w", id, core.ErrConflict)
			}
			return fmt.Errorf("deployment %s is not queued: %w", id, core.ErrConflict)
		}
		return nil
	})
}

func (s *orgStore) RejectAwaitingDeployment(ctx context.Context, id, errMsg string, at time.Time) error {
	if at.IsZero() {
		at = now()
	}
	return s.tx(ctx, func(t *orgStore) error {
		res, err := t.d.q.ExecContext(ctx, `UPDATE deployments SET status = ?, awaiting_since = 0,
			error = CASE WHEN ? <> '' THEN ? ELSE error END,
			finished_at = ?
			WHERE org_id = ? AND id = ? AND status = 'queued' AND awaiting_since <> 0`,
			core.DeployCancelled, errMsg, errMsg, ts(at), t.org, id)
		if err != nil {
			return mapErr(err, "deployment")
		}
		if n, _ := res.RowsAffected(); n == 1 {
			d, err := t.Deployment(ctx, id)
			if err != nil {
				return err
			}
			svc, err := t.Service(ctx, d.ServiceID)
			if err != nil {
				return err
			}
			if svc.Source.Type == core.SourceWorker {
				return t.pruneWorkerVersions(ctx, svc.ProjectID)
			}
			return nil
		}
		if _, err := t.Deployment(ctx, id); err != nil {
			return err
		}
		return fmt.Errorf("deployment %s is not awaiting approval: %w", id, core.ErrConflict)
	})
}

func (s *orgStore) AwaitingDeployments(ctx context.Context) ([]core.Deployment, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+deploymentCols+` FROM deployments WHERE org_id = ? AND awaiting_since <> 0 AND status = 'queued'
		ORDER BY created_at, rowid`, s.org)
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

func (s *orgStore) AddDeploymentApproval(ctx context.Context, a *core.DeploymentApproval) error {
	if a.At.IsZero() {
		a.At = now()
	}
	return s.tx(ctx, func(t *orgStore) error {
		if _, err := t.Deployment(ctx, a.DeploymentID); err != nil {
			return err
		}
		_, err := t.d.q.ExecContext(ctx, `INSERT INTO deployment_approvals(org_id, deployment_id, user_id, decision, comment, at) VALUES (?,?,?,?,?,?)`,
			t.org, a.DeploymentID, a.UserID, a.Decision, a.Comment, ts(a.At))
		return mapErr(err, "deployment approval")
	})
}

func (s *orgStore) DeploymentApprovals(ctx context.Context, deploymentID string) ([]core.DeploymentApproval, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT deployment_id, user_id, decision, comment, at FROM deployment_approvals
		WHERE org_id = ? AND deployment_id = ? ORDER BY at, rowid`, s.org, deploymentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []core.DeploymentApproval{}
	for rows.Next() {
		var a core.DeploymentApproval
		var at int64
		if err := rows.Scan(&a.DeploymentID, &a.UserID, &a.Decision, &a.Comment, &at); err != nil {
			return nil, err
		}
		a.At = fromTS(at)
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *systemStore) AwaitingDeployments(ctx context.Context) ([][2]string, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT org_id, id FROM deployments WHERE awaiting_since <> 0 AND status = 'queued' ORDER BY created_at, rowid`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out [][2]string
	for rows.Next() {
		var p [2]string
		if err := rows.Scan(&p[0], &p[1]); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
